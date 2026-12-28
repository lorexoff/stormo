package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/snapshot"
)

type runOptions struct {
	fresh, follow, detach, failed, localServices bool
	node                                         string
}

// work is one job of this project on the current code.
type work struct {
	project
	name     string
	job      config.Job
	manifest snapshot.Manifest

	// tree returns the commit of the tree, "" if unknown, and whether the tree has
	// changes since. It may have to wait for git.
	tree       func() (commit string, dirty bool)
	only       []model.Failure
	shard      bool   // a part of a job of the project, whose name is not in it
	snapshotID string // of the manifest, once the coordinator has it
}

// staysHere tells whether the job never goes to another machine.
func (w work) staysHere() bool {
	return w.job.Needs.Location == config.LocationLocal
}

// rootHash names the folder of the project, by whatever link it is reached.
func (p project) rootHash() string {
	root := p.root
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:])
}

var machineID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// source tells worktrees apart without telling where they are. The path alone is
// not enough: on another machine, or in another container, it can be the same.
// Without the id of this home only the earlier runs from the folder are lost.
func (a *App) source(p project) string {
	path := filepath.Join(a.Home, "machine-id")
	id, err := nowait.ReadFile(path)
	if err != nil || !machineID.Match(id) {
		id = []byte(newKey())
		if err := errors.Join(os.MkdirAll(a.Home, 0o700), writeFile(path, id)); err != nil {
			a.notice("this folder will not be known again: %v", err)
		}
	}
	sum := sha256.Sum256([]byte(string(id) + p.rootHash()))
	return hex.EncodeToString(sum[:16])
}

func (a *App) run(ctx context.Context, name string, args []string) int {
	var o runOptions
	fl := flags(name)
	fl.BoolVar(&o.fresh, "fresh", false, "")
	fl.BoolVar(&o.follow, "follow", false, "")
	fl.BoolVar(&o.detach, "detach", false, "")
	fl.BoolVar(&o.failed, "failed", false, "")
	fl.BoolVar(&o.localServices, "allow-local-services", false, "")
	fl.StringVar(&o.node, "node", "", "")
	pos, code, done := a.parseWait(fl, args)
	if done {
		return code
	}
	if o.detach && o.follow {
		return a.wrongUsage("--detach does not wait: there is no log to follow", help(name))
	}
	if len(pos) > 1 {
		switch {
		case o.failed:
			return a.onlyOne(name, pos[0], "--failed")
		case o.follow:
			return a.onlyOne(name, pos[0], "--follow")
		case o.localServices:
			return a.onlyOne(name, pos[0], "--allow-local-services")
		}
	}
	p, ok := a.project()
	if !ok {
		return model.ExitConfig
	}
	a.pruneRuns()
	if len(pos) > 1 {
		return a.runSeveral(ctx, p, pos, o)
	}
	w := work{project: p, name: pos[0]}
	if code := a.find(&w); code != model.ExitOK {
		return code
	}
	if w.job.Shards != nil && !o.failed {
		switch {
		case o.follow:
			return a.partsHere(w, "--follow")
		case o.localServices:
			return a.partsHere(w, "--allow-local-services")
		}
		return a.runSeveral(ctx, p, pos, o)
	}
	if code := a.capture(&w); code != model.ExitOK {
		return code
	}
	if o.failed {
		if code := a.onlyFailed(ctx, &w); code != model.ExitOK {
			return code
		}
	}
	return a.start(ctx, w, o)
}

// find looks for the job that w names. Unless it returns ExitOK, it has said why.
func (a *App) find(w *work) int {
	p := w.project
	var ok bool
	if w.job, ok = p.Jobs[w.name]; !ok {
		for base, j := range p.Jobs {
			if names, _ := config.Parts(base, j); slices.Contains(names, w.name) {
				return a.mistake(fmt.Errorf("unknown job %s: it is a part of %s: stormo run %s", w.name, base, base))
			}
		}
		return a.failNext(model.ExitConfig, fmt.Errorf("unknown job %s, available: %s",
			w.name, strings.Join(slices.Sorted(maps.Keys(p.Jobs)), ", ")), &api.Next{Kind: api.NextFix, Command: "stormo jobs"})
	}
	w.job.ProjectSetupSecrets = p.SetupSecrets
	return model.ExitOK
}

// capture takes one copy of the code for jobs of the same project, which are
// found already, as prepare does.
func (a *App) capture(jobs ...*work) int {
	p := jobs[0].project
	// Before and after: if the tree changes in between, whose copy it is cannot be
	// told.
	commit, before := snapshot.Head(p.root)
	manifest, hidden, err := p.snapshot(a.Home, a.notice)
	if err != nil {
		return a.notCopied(p.root, err)
	}
	for _, w := range jobs {
		if err := uncopied(p.root, w.job.Suite, manifest); err != nil {
			return a.mistake(fmt.Errorf("job %s: %w", w.name, err))
		}
	}
	// The copy is over: this look can go on while it is sent.
	type head struct {
		commit string
		dirty  bool
	}
	looked := make(chan head, 1)
	go func() {
		now, after := snapshot.Head(p.root)
		looked <- head{now, before || after || hidden || now != commit}
	}()
	tree := sync.OnceValues(func() (string, bool) {
		h := <-looked
		return h.commit, h.dirty
	})
	for _, w := range jobs {
		w.manifest, w.tree = manifest, tree
	}
	return model.ExitOK
}

// start gives the job to the coordinator, or runs it here.
func (a *App) start(ctx context.Context, w work, o runOptions) int {
	if w.staysHere() {
		plain := &api.Next{Kind: api.NextFix, Command: shellLine("stormo", "run", w.name)}
		if o.node != "" {
			return a.failNext(model.ExitConfig, fmt.Errorf("job %s runs only on this machine: drop --node", w.name), plain)
		}
		if o.detach {
			return a.failNext(model.ExitConfig, fmt.Errorf("job %s runs only on this machine, and only while its command does: drop --detach", w.name), plain)
		}
		return a.runLocal(ctx, w, o)
	}

	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	var id string
	var existed bool
	err := a.sendCode(ctx, c, &w)
	if err == nil && ctx.Err() == nil {
		id, existed, err = a.send(ctx, c, w, o)
	}
	var silent *noAnswer
	switch {
	case id != "":
	case ctx.Err() == nil && errors.As(err, &silent):
		// Nothing was submitted: running here cannot run the job twice.
		switch {
		case c.cfg.Fallback == fallbackNever:
			return a.fail(model.ExitInfra, fmt.Errorf("%w; not running here (fallback: never)", err))
		case o.node != "":
			return a.fail(model.ExitInfra, fmt.Errorf("%w; not running here, --node asks for %s", err, o.node))
		case o.detach:
			return a.fail(model.ExitInfra, fmt.Errorf("%w; not running here, where --detach is not possible", err))
		}
		a.notice("%v; running on this machine", err)
		return a.runLocal(ctx, w, o)
	case ctx.Err() != nil && !unsure(err):
		return a.fail(model.ExitInfra, errors.New("interrupted before the job was submitted"))
	default:
		return a.notSubmitted(err)
	}
	a.submitted(id, w.name, existed)
	if o.detach {
		v, _ := c.job(ctx, id) // to show more than the id, if there is more
		return a.unfinished(id, v)
	}
	// Already said: queued.
	return a.follow(ctx, c, id, o.follow, "job "+id+": queued", !existed)
}

func (a *App) submitted(id, name string, existed bool) {
	if existed {
		a.notice("job %s: same job already active, attached", id)
	} else {
		a.notice("job %s: %s queued", id, name)
	}
}

// lateUpload means that the time to wait was over before the code had arrived.
type lateUpload struct{ after time.Duration }

func (e *lateUpload) Error() string {
	return fmt.Sprintf("the upload of the code is not over after %s, and no job exists yet: what has arrived is not sent again", e.after)
}

// sendCode stores the code of w on the coordinator, within the time to wait.
func (a *App) sendCode(ctx context.Context, c *client, w *work) (err error) {
	limited, cancel := a.transferTime(ctx)
	defer cancel()
	w.snapshotID, err = a.upload(limited, c, *w)
	if err != nil && ctx.Err() == nil && errors.Is(limited.Err(), context.DeadlineExceeded) {
		return &lateUpload{time.Since(a.began).Round(time.Second)}
	}
	return err
}

// send submits a job whose code the coordinator has. existed means that it was
// there already, active, and this command only attaches to it.
func (a *App) send(ctx context.Context, c *client, w work, o runOptions) (id string, existed bool, err error) {
	commit, dirty := w.tree()
	return a.submit(ctx, c, api.SubmitRequest{
		Project: w.Name, Name: w.name, SnapshotID: w.snapshotID, Setup: w.Setup, ForcedNode: o.node,
		Source: a.source(w.project), IdempotencyKey: newKey(), Spec: w.job, Fresh: o.fresh,
		Commit: commit, Dirty: dirty, Only: w.only,
	})
}

// unsure tells whether the job may be there although err says that it is not.
func unsure(err error) bool {
	var lost *lostSubmission
	var refused *refusedAfterLoss
	return errors.As(err, &lost) || errors.As(err, &refused)
}

// notSubmitted ends a command for an error of sendCode or send.
func (a *App) notSubmitted(err error) int {
	var late *lateUpload
	switch {
	case errors.As(err, &late):
		return a.failNext(model.ExitRunning, err, &api.Next{Kind: api.NextWait, Command: a.again})
	case unsure(err):
		return a.failNext(exitCode(err), err, &api.Next{Kind: api.NextWait, Command: "stormo status"})
	case noRoom(err):
		// To try again does not help.
		return a.failNext(exitCode(err), err, &api.Next{Kind: api.NextAsk, Command: a.again})
	}
	return a.fail(exitCode(err), err)
}

func newKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // it never fails
	return hex.EncodeToString(b)
}

// upload stores the snapshot on the coordinator and returns its id. It is safe
// to repeat: what arrived before an interruption is not sent again.
func (a *App) upload(ctx context.Context, c *client, w work) (string, error) {
	var snap api.SnapshotResponse
	if err := c.call(ctx, manifestLimit, "POST", "/v1/snapshots", w.manifest, &snap); err != nil {
		return "", err
	}
	if len(snap.Missing) == 0 {
		return snap.ID, nil
	}
	root, err := os.OpenRoot(w.root)
	if err != nil {
		return "", &refusal{code: model.ExitInfra, message: err.Error()}
	}
	defer root.Close()
	paths := make(map[string]string, len(w.manifest.Entries))
	for _, e := range w.manifest.Entries {
		paths[e.SHA256] = e.Path
	}
	files := make(map[string]snapshot.Entry, len(w.manifest.Entries))
	for _, e := range w.manifest.Entries {
		if e.Link == "" {
			files[e.SHA256] = e
		}
	}
	a.notice("uploading %s", model.Count(len(snap.Missing), "file"))
	for left, empty := snap.Missing, 0; len(left) > 0; {
		n := 0
		err := patient(ctx, func() (err error) {
			n, err = c.uploadStream(ctx, root, files, left)
			return err
		})
		if err == nil {
			left = left[n:]
			continue
		}
		var cut *noAnswer
		if !errors.As(err, &cut) || ctx.Err() != nil {
			return "", err
		}
		// What arrived before the connection broke is stored. The line that broke
		// may need a moment to come back.
		var now api.SnapshotResponse
		wait := 100 * time.Millisecond
		for start := time.Now(); ; wait = min(2*wait, 5*time.Second) {
			err := c.call(ctx, manifestLimit, "POST", "/v1/snapshots", w.manifest, &now)
			if err == nil {
				break
			}
			var silent *noAnswer
			if !errors.As(err, &silent) || time.Since(start) >= a.submitFor || !sleep(ctx, wait) {
				return "", err
			}
		}
		// One large file can be cut with nothing whole arrived, as when the address of
		// the coordinator changes: a second such round is the end.
		if len(now.Missing) < len(left) {
			empty = 0
		} else if empty++; empty == 2 {
			return "", err
		}
		a.notice("%v; going on with the last %s", err, model.Count(len(now.Missing), "file"))
		left = now.Missing
	}
	return snap.ID, nil
}

// uploadStream sends the contents that one stream has room for and returns how
// many they are.
func (c *client) uploadStream(ctx context.Context, root *os.Root, files map[string]snapshot.Entry, shas []string) (n int, err error) {
	ctx, s := watch(ctx)
	defer s.stop()
	body, w := io.Pipe()
	written := make(chan error, 1)
	go func() {
		var err error
		n, err = writeContents(w, root, files, shas)
		_ = w.CloseWithError(err)
		written <- err
	}()
	res, err := c.once(ctx, "POST", "/v1/blobs", s.Reader(body))
	_ = body.Close() // refused halfway: nobody reads the rest
	var broken *refusal
	if errors.As(<-written, &broken) {
		return 0, broken // the reason why the request failed
	}
	if err != nil {
		return 0, err
	}
	return n, res.Body.Close()
}

func writeContents(w io.Writer, root *os.Root, files map[string]snapshot.Entry, shas []string) (n int, err error) {
	out := api.NewContentWriter(w)
	for _, sha := range shas {
		e, ok := files[sha]
		if !ok {
			return n, &refusal{code: model.ExitInfra, message: "the coordinator asks for a file that is not in the snapshot"}
		}
		if e.Size > api.MaxContent {
			return n, &refusal{code: model.ExitConfig, message: fmt.Sprintf("%s is over %d GiB: leave it out with snapshot.exclude", e.Path, api.MaxContent>>30)}
		}
		if !out.Fits(e.Size) {
			break
		}
		if err := addFile(out, root, e); err != nil {
			return n, err
		}
		n++
	}
	return n, out.Close()
}

func addFile(out *api.ContentWriter, root *os.Root, e snapshot.Entry) error {
	changed := func(err error) error {
		return &refusal{code: model.ExitInfra, message: "the file changed while it was being sent: " + err.Error()}
	}
	f, err := nowait.OpenIn(root, filepath.FromSlash(e.Path))
	if err != nil {
		return changed(err)
	}
	defer f.Close()
	h := sha256.New()
	err = out.Add(e.SHA256, e.Size, io.TeeReader(f, h))
	if err == nil && hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
		return changed(fmt.Errorf("%s: its content is not the one that was copied", e.Path))
	}
	if errors.Is(err, api.ErrContentSize) {
		return changed(fmt.Errorf("%s: %w", e.Path, err))
	}
	return err
}

// lostSubmission means that the answer got lost: the job may be there.
type lostSubmission struct{ err error }

func (e *lostSubmission) Error() string {
	return "the coordinator may have accepted this job, but its answer was lost (" + e.err.Error() +
		"); not running it here. Check \"stormo status\" before running it again: the same command attaches to the job " +
		"only while it is active, and never with --fresh, which starts another"
}

// refusedAfterLoss is a refusal after a try whose answer got lost.
type refusedAfterLoss struct{ error }

func (e *refusedAfterLoss) Error() string {
	return e.error.Error() + "; an earlier try got no answer, so the job may already exist: check \"stormo status\""
}

func (e *refusedAfterLoss) Unwrap() error { return e.error }

var jobID = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

// submit sends the job, again with the same key while the answer gets lost. An
// error is a *noAnswer only if the job was certainly not submitted.
func (a *App) submit(ctx context.Context, c *client, req api.SubmitRequest) (id string, existed bool, err error) {
	sent := false
	wait := 100 * time.Millisecond
	for start := time.Now(); ; wait = min(2*wait, 5*time.Second) {
		var res api.SubmitResponse
		// Not cut by Ctrl-C: the id is what tells the user how to go on.
		err := c.call(context.WithoutCancel(ctx), callLimit, "POST", "/v1/jobs", req, &res)
		var silent *noAnswer
		switch {
		case err == nil && jobID.MatchString(res.ID) && !strings.HasPrefix(res.ID, localPrefix):
			return res.ID, res.Existed, nil
		case err == nil:
			return "", false, &refusal{code: model.ExitInfra, message: "the coordinator answered with an invalid job id"}
		case errors.As(err, &silent):
			if !sent && notSent(err) {
				return "", false, err
			}
			sent = true
		case !sent:
			return "", false, err
		case exitCode(err) != model.ExitInfra:
			return "", false, &refusedAfterLoss{err}
		}
		if time.Since(start) >= a.submitFor || !sleep(ctx, wait) {
			return "", false, &lostSubmission{err}
		}
	}
}

func (a *App) wait(ctx context.Context, name string, args []string) int {
	pos, code, done := a.parseWait(flags(name), args)
	if done {
		return code
	}
	id := pos[0]
	if len(pos) > 1 && name == "attach" {
		return a.onlyOne(name, id)
	}
	if len(pos) > 1 {
		return a.waitSeveral(ctx, pos)
	}
	if !jobID.MatchString(id) {
		return a.unknownJob(id)
	}
	if strings.HasPrefix(id, localPrefix) {
		return a.localWait(ctx, id, name == "attach")
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	return a.follow(ctx, c, id, name == "attach", "", false)
}

func (a *App) unknownJob(id string) int {
	return a.failNext(model.ExitConfig, fmt.Errorf("unknown job %q", id), &api.Next{Kind: api.NextFix, Command: "stormo status"})
}

// failJob is fail for a request about a job that somebody named.
func (a *App) failJob(err error) int {
	if unknown(err) {
		return a.failNext(exitCode(err), err, &api.Next{Kind: api.NextFix, Command: "stormo status"})
	}
	return a.fail(exitCode(err), err)
}

// unknown tells whether the coordinator does not know what was asked for.
func unknown(err error) bool {
	var no *refusal
	return errors.As(err, &no) && no.status == http.StatusNotFound && !no.foreign
}

// noRoom tells whether the disk of the coordinator is full, or nearly.
func noRoom(err error) bool {
	var no *refusal
	return errors.As(err, &no) && no.status == http.StatusInsufficientStorage && !no.foreign
}

func (c *client) job(ctx context.Context, id string) (v api.JobView, err error) {
	err = c.call(ctx, callLimit, "GET", "/v1/jobs/"+id, nil, &v)
	if err == nil && v.Job.ID != id {
		err = &refusal{code: model.ExitConfig, message: fmt.Sprintf(
			"%s answered about another job than %s: check the URL in %s", c.cfg.Coordinator, id, c.source)}
	}
	// Any other word would count as the end of the job.
	if err == nil && !v.Job.State.Known() {
		return api.JobView{}, &refusal{code: model.ExitConfig, message: fmt.Sprintf(
			"%s gave job %s a state that this stormo does not know: update the older of the two", c.cfg.Coordinator, id)}
	}
	// Whatever the node or the coordinator says: only some tests were asked for.
	v.Job.Outcome.Partial = v.Job.Outcome.Partial || len(v.Job.Only) > 0 && v.Job.State.Final()
	// An earlier coordinator does not bound what nodes say. What to do is only for
	// the command line to say.
	v.Job.Outcome.Bound()
	plainJob(&v.Job)
	movedTests(&v)
	v.Next, v.Check, v.Hint, v.LogEnd = nil, nil, "", nil
	if v.Comparison != nil {
		v.Comparison.Command = ""
	}
	return v, err
}

// follow waits for a job to end. Leaving it, for any reason, never cancels the
// job: the process may be closed by a tool limit or by a sleeping laptop.
// shown is the progress line that does not need saying again. After the limit it
// looks once more, so that a job that has just ended is never missed.
// With ours this command has just submitted the job.
func (a *App) follow(ctx context.Context, c *client, id string, follow bool, shown string, ours bool) int {
	var last api.JobView
	began := time.Now()
	var lost time.Time // when the coordinator stopped answering
	said, warned := time.Now(), false
	log := &logTail{id: id, out: a.followWriter()}
	explained := "" // the line whose reason has been said
	for {
		late := a.late()
		v, err := c.job(ctx, id)
		switch {
		case ctx.Err() != nil:
			return a.stopWaiting(id, last)
		case err == nil && last.Job.ID != "" && !v.Job.Created.Equal(last.Job.Created),
			unknown(err) && (shown != "" || last.Job.ID != ""):
			// Not to be waited for again: the number can be that of another job.
			return a.failNext(model.ExitConfig, fmt.Errorf("job %s is not known any more, or another job has its number: the coordinator was "+
				"restored from a copy, or its data started anew. How the job ended is not known", id), &api.Next{Kind: api.NextAsk, Command: "stormo status"})
		case err == nil:
			last, lost = v, time.Time{}
			line := progress(v.Job)
			if !v.Job.State.Final() && (a.tty && line != shown || !a.tty && time.Since(said) >= a.quiet) {
				why := ""
				if line != explained {
					why = because(v.Job)
					explained = line
				}
				a.notice("%s%s", line, why)
				shown, said = line, time.Now()
			}
			if follow {
				a.tail(ctx, c, log)
			}
			if v.Job.State.Final() {
				return a.conclude(ctx, c, v)
			}
		case unknown(err):
			return a.failJob(err) // nobody has seen this job
		case exitCode(err) != model.ExitInfra:
			// The job is there: the command that submitted it could start another.
			return a.failNext(exitCode(err), err, &api.Next{Kind: api.NextAsk, Command: nextWait(id).Command})
		default:
			if lost.IsZero() {
				lost = time.Now()
				if a.tty || !warned {
					a.notice("%v; the job keeps running, retrying", err)
				}
				warned = true
			}
			if time.Since(lost) >= a.outage {
				return a.failNext(model.ExitInfra, fmt.Errorf("no coordinator for %s: %w. The job may still be running, continue with: stormo wait %s",
					a.outage, err, id), nextWait(id))
			}
		}
		if late {
			return a.unfinished(id, last)
		}
		created := last.Job.Created
		if ours {
			created = began // the coordinator may have another clock
		}
		if !a.pause(ctx, lookAgain(began, created)) {
			return a.stopWaiting(id, last)
		}
	}
}

// late tells whether the time to wait is over.
func (a *App) late() bool { return a.waitLimit > 0 && time.Since(a.began) >= a.waitLimit }

// transferTime limits a transfer to what is left of the time to wait, but never to
// less than a.grace, or it would not get on.
func (a *App) transferTime(ctx context.Context) (context.Context, context.CancelFunc) {
	if a.waitLimit == 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, max(a.grace, a.waitLimit-time.Since(a.began)))
}

// lookAgain is how long to wait for the next look at a job, if nothing says
// less: a tenth of its life, so that a short job does not seem longer than it
// was and a long one is not asked about often. The coordinator's clock may be
// ahead, and the job seem younger; it has lived at least since began, by this one.
func lookAgain(began, created time.Time) time.Duration {
	life := time.Since(began)
	if !created.IsZero() {
		life = max(life, time.Since(created))
	}
	return life / 10
}

// pause sleeps for d, within the limits of a look at a job, or until the time to
// wait is over if that is sooner. It returns false if ctx ends.
func (a *App) pause(ctx context.Context, d time.Duration) bool {
	d = min(max(d, a.soon), a.poll)
	if a.waitLimit > 0 {
		d = min(d, max(0, a.waitLimit-time.Since(a.began)))
	}
	return sleep(ctx, d)
}

func (a *App) stopWaiting(id string, last api.JobView) int {
	a.endLog()
	a.notice("stopped waiting, the job keeps running: stormo wait %s", id)
	return a.unfinished(id, last)
}

// because is why a job waits, to say after progress. It is apart: it holds
// measures of the nodes, which change at every look.
func because(j model.Job) string {
	if j.State.Final() || j.State == model.JobRunning || j.Wait == model.WaitNone || j.WaitReason == "" {
		return ""
	}
	return ": " + model.OneLine(j.WaitReason, 300)
}

// progress says where a job is, without why it waits.
func progress(j model.Job) string {
	switch {
	case j.State.Final():
		return fmt.Sprintf("job %s: %s", j.ID, j.State)
	case j.State == model.JobRunning && j.NodeID == thisMachine:
		return fmt.Sprintf("job %s: running on this machine", j.ID)
	case j.State == model.JobRunning:
		return fmt.Sprintf("job %s: running on %s", j.ID, j.NodeID)
	case j.Wait == model.WaitNone && j.WaitReason == "":
		return fmt.Sprintf("job %s: queued", j.ID)
	case j.Wait == model.WaitNone:
		return fmt.Sprintf("job %s: queued: %s", j.ID, j.WaitReason)
	}
	return fmt.Sprintf("job %s: waiting, %s", j.ID, j.Wait)
}

// followWriter is where the log goes while it is followed: with --json, stdout
// is for the result.
func (a *App) followWriter() io.Writer {
	w := &untilBroken{w: a.Stdout}
	if a.json {
		w.w = a.Stderr
	}
	a.log = w
	return w
}

// endLog closes the last line of a log that was followed, before anything else is
// said.
func (a *App) endLog() {
	if a.log != nil && a.log.open {
		_, _ = a.log.Write([]byte("\n"))
	}
}

// untilBroken stops writing at the first error: a reader that went away ends
// the following, not the job.
type untilBroken struct {
	w      io.Writer
	broken bool
	open   bool // the last line has no end yet
}

func (u *untilBroken) Write(p []byte) (int, error) {
	if len(p) > 0 {
		u.open = p[len(p)-1] != '\n'
	}
	if !u.broken {
		_, err := u.w.Write(p)
		u.broken = err != nil
	}
	return len(p), nil
}

// logTail is how far the log of a job has been printed.
type logTail struct {
	id     string
	out    io.Writer
	lease  string
	offset int64
}

// tail prints what is new in the log. A new attempt is read from the start. A
// failure is left to the next round.
func (a *App) tail(ctx context.Context, c *client, t *logTail) {
	ctx, cancel := a.transferTime(ctx)
	defer cancel()
	ctx, s := watch(ctx)
	defer s.stop()
	res, err := c.do(ctx, "GET", "/v1/jobs/"+t.id+"/log?from="+strconv.FormatInt(t.offset, 10), nil)
	if err != nil {
		return
	}
	defer res.Body.Close()
	if lease := res.Header.Get(api.HeaderLease); lease != t.lease {
		again := t.offset > 0
		if t.lease != "" {
			a.notice("job %s: new attempt, its log starts over", t.id)
		}
		t.lease, t.offset = lease, 0
		if again { // this answer started in the middle of the new log
			a.tail(ctx, c, t)
			return
		}
	}
	n, _ := io.Copy(t.out, s.Reader(res.Body))
	t.offset += n
}

func jobExitCode(j model.Job) int {
	switch j.State {
	case model.JobSucceeded:
		return model.ExitOK
	case model.JobInfraFailed:
		return model.ExitInfra
	case model.JobNoNode:
		return model.ExitNoNode
	case model.JobFailed:
		if j.Outcome.ExitCode == model.ExitConfig {
			return model.ExitConfig
		}
	}
	return model.ExitJobFailed
}

// runDir is the folder of a run. Only a job id becomes a path.
func (a *App) runDir(id string) (string, error) {
	if !jobID.MatchString(id) {
		return "", fmt.Errorf("invalid job id %q", id)
	}
	return filepath.Join(a.Home, "runs", id), nil
}

// conclude fetches log and artifacts of a finished job and shows its result.
// The job is the one asked for: c.job has checked it.
func (a *App) conclude(ctx context.Context, c *client, v api.JobView) int {
	dir, err := a.runDir(v.Job.ID)
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	limited, cancel := a.transferTime(ctx)
	defer cancel()
	incomplete := a.download(limited, c, dir, v.Job)
	return a.show(v, dir, incomplete)
}

// lock waits until no other command holds the lock of path, or ctx ends.
func (a *App) lock(ctx context.Context, path, waitingFor string) (func(), error) {
	for waiting := false; ; waiting = true {
		unlock, err := platform.TryLock(path)
		if !errors.Is(err, platform.ErrLocked) {
			return unlock, err
		}
		if !waiting && waitingFor != "" {
			a.notice("waiting for %s", waitingFor)
		}
		if !sleep(ctx, 200*time.Millisecond) {
			return nil, errors.New("interrupted while waiting for " + waitingFor)
		}
	}
}

func writeFile(path string, b []byte) error {
	return archive.WriteAtomic(path, 0o600, func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
}

func (a *App) results(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	check := fl.Bool("check", false, "")
	pos, code, done := a.parseWait(fl, args)
	if done {
		return code
	}
	id := pos[0]
	if len(pos) > 1 && *check {
		return a.checkSeveral(ctx, pos)
	}
	if len(pos) > 1 {
		return a.onlyOne(name, id)
	}
	if !jobID.MatchString(id) {
		return a.unknownJob(id)
	}
	if strings.HasPrefix(id, localPrefix) {
		return a.localResults(ctx, id, *check)
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	v, err := c.job(ctx, id)
	if err != nil {
		return a.failJob(err)
	}
	if !v.Job.State.Final() {
		return a.unfinished(id, v)
	}
	if *check {
		return a.check([]part{{id: id, view: v}})
	}
	return a.conclude(ctx, c, v)
}

// cancel does all it can with each id, and ends with the worst exit code.
func (a *App) cancel(ctx context.Context, name string, args []string) int {
	ids, code, done := a.parse(flags(name), args, some)
	if done {
		return code
	}
	var c *client
	worst := model.ExitOK
	for _, id := range ids {
		switch {
		case !jobID.MatchString(id):
			code = a.unknownJob(id)
		case strings.HasPrefix(id, localPrefix):
			code = a.fail(model.ExitConfig, fmt.Errorf("%s runs without the coordinator: stop it with Ctrl-C where it runs", id))
		default:
			if c == nil {
				var ok bool
				if c, ok = a.client(); !ok {
					return model.ExitConfig
				}
			}
			code = model.ExitOK
			if err := c.call(ctx, callLimit, "POST", "/v1/jobs/"+id+"/cancel", nil, nil); err != nil {
				var no *refusal
				if !errors.As(err, &no) { // what did not arrive does not say which job
					err = fmt.Errorf("job %s: %w", id, err)
				}
				code = a.failJob(err)
			} else {
				fmt.Fprintf(a.Stdout, "job %s: cancel requested\n", id)
			}
		}
		worst = max(worst, code)
	}
	return worst
}
