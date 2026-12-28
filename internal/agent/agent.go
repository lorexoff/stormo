// Package agent is the node side of Stormo: it reports the node, asks the
// coordinator for work, runs it and delivers logs, artifacts and results,
// through network failures and restarts.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/runner"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/tlsid"
	"github.com/lorexoff/stormo/internal/workspace"
)

const (
	defaultMaxJobs = 3
	// The coordinator holds a request for work for 30 s. An empty answer well
	// before that means that another agent uses the same token.
	earlyAnswer = 5 * time.Second
	// holdEvery is how often an agent that asks for no work looks whether it may.
	holdEvery = time.Second
	// fetchPatience is how long a failing download is tried again.
	fetchPatience = 2 * time.Minute
)

// Config configures the agent. URL, Token, WorkRoot and SpoolDir are required.
// Without a Fingerprint the system must trust the coordinator's certificate.
type Config struct {
	URL, Fingerprint, Token, WorkRoot, SpoolDir string
	Version                                     string // of the program, told at each heartbeat
	// Home is where the agent tells its state, and looks whether it may start jobs:
	// see package live. Empty: neither.
	Home string

	MaxJobs int              // default 3
	Limits  model.NodeLimits // those not set are the coordinator's
	// Only reads again whose jobs this node takes, which Limits.Only says at the
	// start. While it fails the node takes nobody's. Nil: it never changes.
	Only func() ([]string, error)
	// KeepFolders is how long the folders of a project stay with no job using
	// them. 0: for ever.
	KeepFolders time.Duration
	SecretsDir  string // holds <project>.env for each project that has secrets
	// Hide returns what else on this machine a job could read and must not show,
	// for each job again. Token is hidden anyway. Can be nil.
	Hide func() []string

	Detect  func(context.Context) model.NodeInfo                 // slow; default platform.Detect
	Refresh func(context.Context, model.NodeInfo) model.NodeInfo // default platform.Refresh

	// Others, if there is one, is where else to look for the coordinator, asked at
	// each new connection from any goroutine. Told receives the addresses that its
	// answers give.
	Others func() []string
	Told   func(string)

	HeartbeatEvery time.Duration // default model.HeartbeatEvery
	Log            *slog.Logger  // default slog.Default
}

// dialLimit is for all the addresses of the coordinator together: within the limit
// of a heartbeat.
const dialLimit = 5 * time.Second

type agent struct {
	cfg       Config
	log       *slog.Logger
	transport *http.Transport
	client    *http.Client
	unlock    func()

	ready chan struct{} // closed once info is known
	freed chan struct{} // holds one event: there may be room for a job
	asked chan []string // holds the commands of one answer to a heartbeat, for looks
	found chan struct{} // holds one event: looks has something new to tell
	news  chan struct{} // holds one event: the state for "stormo update" changed

	holding bool // last logged; owned by polls

	secretsErr, onlyErr string // last logged; owned by setInfo

	mu       sync.Mutex // guards what follows, never held during I/O
	info     model.NodeInfo
	commands map[string]bool     // which are in the PATH; replaced as a whole by looks
	projects []string            // with a warm workspace, most recent first
	attempts map[string]*attempt // by lease: confirmed and not yet delivered
	pruning  chan struct{}       // closed when the prune in progress ends
	refused  bool                // the coordinator no longer takes the token
	unread   bool                // whose jobs to take could not be read again
	echo     []string            // the list that the last answer to a heartbeat repeated
	state    live.Agent          // but for its jobs, which are among attempts

	// Changed by tests only.
	writeLog func(*os.File, []byte) (int, error)
	keepFile func(ctx context.Context, root *os.Root, name, target string) error
}

// attempt is a confirmed lease until its result is delivered.
type attempt struct {
	lease, dir string // its directory in the spool
	record            // owned by the goroutine of the attempt
	unsaved    bool   // the spool lacks the outcome; same owner

	running, lost bool   // guarded by agent.mu
	stop          func() // ends the job, whose outcome is still delivered
	drop          func() // ends the delivery too
}

// Run works until ctx ends, then stops its jobs and returns. What it could not
// deliver by then stays in SpoolDir for the next start.
func Run(ctx context.Context, cfg Config) error {
	a, err := newAgent(cfg)
	if err != nil {
		return err
	}
	a.run(ctx)
	return nil
}

func newAgent(cfg Config) (*agent, error) {
	if cfg.MaxJobs <= 0 {
		cfg.MaxJobs = defaultMaxJobs
	}
	if cfg.HeartbeatEvery <= 0 {
		cfg.HeartbeatEvery = model.HeartbeatEvery
	}
	if cfg.Detect == nil {
		cfg.Detect = platform.Detect
	}
	if cfg.Refresh == nil {
		cfg.Refresh = platform.Refresh
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Others == nil {
		cfg.Others = func() []string { return nil }
	}
	if cfg.Only == nil {
		only := cfg.Limits.Only
		cfg.Only = func() ([]string, error) { return only, nil }
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	// The token goes with every request.
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, errors.New("invalid coordinator URL") // the error would repeat it, password included
	}
	if u.Scheme != "https" {
		return nil, errors.New("the coordinator URL must start with https://: anything else would send the token unencrypted")
	}
	verify, err := tlsid.ClientConfig(cfg.Fingerprint)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{cfg.WorkRoot, cfg.SpoolDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	unlock, err := platform.TryLock(filepath.Join(cfg.SpoolDir, "lock"))
	if errors.Is(err, platform.ErrLocked) {
		return nil, fmt.Errorf("another agent is using %s", cfg.SpoolDir)
	}
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The token goes to the coordinator and nowhere else.
	transport.Proxy = nil
	transport.TLSClientConfig = verify
	tlsid.UseAddresses(transport, dialLimit, cfg.Others)
	// Longer than an upload may stand still, so a body never leaves before the
	// coordinator has accepted it.
	transport.ExpectContinueTimeout = 2 * stallLimit
	a := &agent{
		cfg: cfg, log: cfg.Log, unlock: unlock, transport: transport,
		// A redirect would be an answer nobody checked.
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		ready:  make(chan struct{}), freed: make(chan struct{}, 1),
		asked: make(chan []string, 1), found: make(chan struct{}, 1), commands: map[string]bool{},
		news: make(chan struct{}, 1), state: live.Agent{Process: live.Self(cfg.Version)},
		projects: warmProjects(cfg.WorkRoot), attempts: map[string]*attempt{},
		writeLog: (*os.File).Write, keepFile: keepFile,
	}
	if info, ok := loadInfo(cfg.SpoolDir); ok {
		a.setInfo(info)
	}
	if err := a.loadSpool(); err != nil {
		unlock()
		return nil, err
	}
	return a, nil
}

func (a *agent) run(ctx context.Context) {
	defer a.unlock()
	defer a.transport.CloseIdleConnections()

	// Results left by an earlier run. Nobody else uses the map yet.
	var left []func()
	for _, at := range a.attempts {
		sending, cancel := context.WithCancel(context.WithoutCancel(ctx))
		at.drop = cancel
		left = append(left, func() {
			defer cancel()
			a.deliver(ctx, sending, cancel, at)
		})
	}

	// Heartbeats go on while jobs are being stopped: with the lease expired,
	// another node could start one that is still running here.
	beating, stopBeating := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBeating()
	var beats, work sync.WaitGroup
	beats.Go(func() { a.heartbeats(beating) })
	if a.cfg.Home != "" {
		beats.Go(func() { a.tellState(beating) })
	}

	workspace.EndLeftovers(a.cfg.WorkRoot) // before any lane is taken
	go a.sweeps(ctx)                       // not waited for: a stop does not wait for a deletion
	for _, deliver := range left {
		work.Go(deliver)
	}
	work.Go(func() { a.detection(ctx) })
	work.Go(func() { a.looks(ctx) })
	work.Go(func() { a.prunes(ctx) })
	work.Go(func() { a.polls(ctx, &work) })

	work.Wait()
	stopBeating()
	beats.Wait()
}

// polls asks for work, one request at a time, while there is room for a job.
func (a *agent) polls(ctx context.Context, work *sync.WaitGroup) {
	if !wait(ctx, a.ready) { // a lease without heartbeats would expire
		return
	}
	var failures backoff
	for a.hasRoom(ctx) {
		asked := time.Now()
		var got api.Assignment
		err := a.call(ctx, pollLimit, "POST", "/v1/agent/poll", nil, &got)
		switch {
		case ctx.Err() != nil:
			return // an assignment on its way expires unconfirmed
		case err != nil:
			a.logFailure("ask for work", "", err)
			failures.wait(ctx)
			continue
		case got.Lease == "":
			if time.Since(asked) < earlyAnswer {
				_ = sleep(ctx, earlyAnswer)
			}
		case !leaseName.MatchString(got.Lease):
			a.log.Error("assignment with an invalid lease", "job", got.Job.ID)
			failures.wait(ctx)
			continue
		default:
			if !a.take(ctx, got, work) {
				failures.wait(ctx) // the next heartbeat tells the coordinator
				continue
			}
		}
		failures = backoff{}
	}
}

// hasRoom waits until fewer than MaxJobs jobs run, the coordinator takes the token,
// it is sure whose jobs it would give, and "stormo update" does not hold the agent.
// It returns false when ctx ends.
// Attempts that only wait for their delivery do not count.
func (a *agent) hasRoom(ctx context.Context) bool {
	for ctx.Err() == nil {
		held := a.onHold()
		n := 0
		a.mu.Lock()
		for _, at := range a.attempts {
			if at.running {
				n++
			}
		}
		// A coordinator that has not repeated the list does not know it: it is of an
		// earlier version, or has not heard yet of a new choice.
		only := a.info.Limits.Only
		closed := a.refused || a.unread || len(only) > 0 && !slices.Equal(a.echo, only)
		a.mu.Unlock()
		if n < a.cfg.MaxJobs && !closed && !held {
			return true
		}
		select {
		case <-a.freed:
		case <-time.After(holdEvery):
		case <-ctx.Done():
		}
	}
	return false
}

// onHold looks whether "stormo update" holds the agent, and says so in its state.
// Only polls calls it, which alone starts jobs, and between two of them: once the
// state says it, no job starts until the hold is gone.
func (a *agent) onHold() bool {
	id, held := a.lookHold()
	a.mu.Lock()
	changed := a.state.Held != id
	a.state.Held = id
	a.mu.Unlock()
	if changed {
		a.tell()
	}
	if held != a.holding {
		a.holding = held
		if held {
			a.log.Info("no job starts here for now: \"stormo update\" holds the agent, or another program that locked the file agent/hold")
		} else {
			a.log.Info("jobs can start here again")
		}
	}
	return held
}

func (a *agent) lookHold() (id string, held bool) {
	if a.cfg.Home == "" {
		return "", false
	}
	return live.Held(a.cfg.Home)
}

func (a *agent) tell() {
	select {
	case a.news <- struct{}{}:
	default:
	}
}

// tellState keeps the file of the state up to date. It is apart from what it tells
// of: neither a heartbeat nor a job waits for the disk.
func (a *agent) tellState(ctx context.Context) {
	last := ""
	for {
		a.mu.Lock()
		s := a.state
		for _, at := range a.attempts {
			// unsaved is set before running ends, and never again.
			if at.running || at.unsaved {
				s.Jobs++
			}
		}
		a.mu.Unlock()
		err := live.WriteAgent(a.cfg.Home, s)
		if err == nil {
			last = ""
			if !wait(ctx, a.news) {
				return
			}
			continue
		}
		if text := err.Error(); text != last { // once, not at every try
			last = text
			a.log.Warn("cannot say in a file what the agent does, so \"stormo update\" will not know", "err", err)
		}
		if !sleep(ctx, a.cfg.HeartbeatEvery) {
			return
		}
	}
}

func (a *agent) wakePolls() {
	select {
	case a.freed <- struct{}{}:
	default:
	}
}

// take confirms an assignment and starts its job. It returns false for a job that
// this node must not take. Whose it is counts before the confirmation: an
// assignment that was never confirmed is no attempt, and costs the job nothing.
func (a *agent) take(ctx context.Context, got api.Assignment, work *sync.WaitGroup) bool {
	log := a.log.With("job", got.Job.ID)
	a.mu.Lock()
	known := a.attempts[got.Lease] != nil
	a.mu.Unlock()
	if known {
		log.Warn("assignment received twice")
		return true
	}
	// Read now: the choice can be newer than the last refresh and than the request
	// for work, which stays open for long.
	only, err := a.cfg.Only()
	why := model.NodeLimits{Only: only}.Refuses(got.Job.Submitter)
	if err != nil {
		why = "cannot read whose jobs it takes: " + err.Error()
	}
	if why != "" {
		log.Warn("job not started: this node " + why)
		return false
	}
	// The request for work was open when the hold began.
	if _, held := a.lookHold(); held {
		log.Info("job not started: \"stormo update\" holds the agent")
		return false
	}
	// A request on its way ends also when the agent stops: otherwise nobody
	// would know whether the job has started.
	confirming := context.WithoutCancel(ctx)
	err = a.retry(ctx, "confirm", got.Job.ID, 0, isLost, func() error {
		return a.call(confirming, callLimit, "POST", leasePath(got.Lease, "confirm"), nil, nil)
	})
	if err != nil {
		log.Info("job not started", "err", err)
		return true
	}
	log.Info("job started", "project", got.Job.Project)

	running, stop := context.WithCancel(ctx)
	sending, giveUp := context.WithCancel(context.WithoutCancel(ctx))
	at := &attempt{
		lease: got.Lease, dir: filepath.Join(a.cfg.SpoolDir, got.Lease), record: record{Job: got.Job.ID, Coordinator: a.coordinator()},
		running: true, stop: stop, drop: func() { stop(); giveUp() },
	}
	a.mu.Lock()
	a.attempts[at.lease] = at
	a.mu.Unlock()
	a.tell()
	work.Go(func() {
		defer giveUp()
		o := a.execute(running, at, got.Job)
		stop()
		if !a.isLost(at) {
			at.Outcome = &o
			if err := at.save(at.dir); err != nil {
				at.unsaved = true
				log.Error("the result would not survive a crash", "err", pathless(err))
			}
		}
		a.mu.Lock()
		at.running = false
		a.mu.Unlock()
		a.tell()
		a.wakePolls()
		a.deliver(ctx, sending, giveUp, at)
	})
	return true
}

// execute runs a job and leaves its log and artifacts in the spool.
func (a *agent) execute(ctx context.Context, at *attempt, job model.Job) model.Outcome {
	// A crash from here on leaves an attempt without a result behind.
	err := os.MkdirAll(at.dir, 0o700)
	if err == nil {
		err = at.save(at.dir)
	}
	if err != nil {
		return infra(ctx, model.CauseDisk, "", err)
	}
	f, err := nowait.OpenFile(at.logFile(), os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return infra(ctx, model.CauseDisk, "", err)
	}
	defer f.Close()

	streaming, endStream := context.WithCancel(ctx)
	streamed := make(chan struct{})
	go func() { defer close(streamed); a.streamLog(streaming, at) }()
	defer func() { endStream(); <-streamed }()

	ws, unlock, err := a.lane(job)
	if err != nil {
		return infra(ctx, model.CauseSync, runner.StageSync, err)
	}
	defer unlock()
	// Read again for every job. The node had them when it got this one.
	secrets, err := PickSecrets(a.cfg.SecretsDir, job.Project, job.Spec.SecretNames())
	if err != nil {
		return model.Outcome{Cause: model.CauseConfig, ExitCode: model.ExitConfig, Stage: runner.StageSetup, Reason: err.Error(), Summary: err.Error()}
	}
	var manifest snapshot.Manifest
	if err := a.fetchManifest(ctx, job, &manifest); err != nil {
		return infra(ctx, model.CauseSync, runner.StageSync, err)
	}
	if len(job.Spec.Needs.Services) > 0 && !a.awaitPrune(ctx) {
		return infra(ctx, model.CauseServices, runner.StageServices, ctx.Err())
	}

	a.mu.Lock()
	tools := a.info.Tools
	a.mu.Unlock()
	log := &logWriter{f: f, write: a.writeLog}
	hide := []string{a.cfg.Token}
	if a.cfg.Hide != nil {
		hide = append(hide, a.cfg.Hide()...)
	}
	r := runner.Run(ctx, ws, runner.Request{
		JobID: job.ID, Node: job.NodeID, Setup: job.Setup, Job: job.Spec, Manifest: manifest, Tools: tools, Fresh: job.Fresh, Only: job.Only,
		Commit: job.Commit, Dirty: job.Dirty,
		Secrets: secrets, Hide: hide, Log: log,
		Fetch: func(shas []string, save func(string, io.Reader) error) error {
			return a.fetchContents(ctx, at.Job, job.SnapshotID, shas, save)
		},
	})
	defer a.refreshProjects()
	if ctx.Err() != nil && (r.Cancelled || r.Cause.Infra()) {
		return stopped()
	}
	o := r.Outcome()
	if log.err != nil {
		if o.Success {
			return infra(ctx, model.CauseDisk, r.Stage, fmt.Errorf("write the job log: %w", pathless(log.err)))
		}
		at.Missing = append(at.Missing, missed("the rest of the log", log.err))
	}
	// While the lane is still locked: the next job rewrites the workspace.
	if err := a.keepArtifacts(ctx, at, ws.Dir(), r.Artifacts); err != nil && o.Success {
		return infra(ctx, model.CauseDisk, stageArtifacts, err)
	}
	return o
}

// infra is the outcome of an attempt the machinery failed, or that was
// interrupted: then the error is only a consequence.
func infra(ctx context.Context, cause model.Cause, stage string, err error) model.Outcome {
	if ctx.Err() != nil {
		return stopped()
	}
	err = pathless(err)
	return model.Outcome{Cause: cause, ExitCode: model.ExitInfra, Stage: stage, Reason: err.Error(), Summary: err.Error()}
}

func stopped() model.Outcome {
	const reason = "the agent stopped before the job ended"
	return model.Outcome{Cause: model.CauseAgentStopped, ExitCode: model.ExitInfra, Reason: reason, Summary: reason}
}

// logWriter keeps a full disk from ending the job as if its command had failed.
type logWriter struct {
	f     *os.File
	write func(*os.File, []byte) (int, error)
	err   error
}

func (w *logWriter) Write(p []byte) (int, error) {
	if w.err == nil {
		_, w.err = w.write(w.f, p)
	}
	return len(p), nil
}

// lane locks a free workspace of the project for the person who sent the job.
// Both names come from the coordinator and become a path, so each is checked on
// its own: an empty person would get the folder of the local access.
func (a *agent) lane(job model.Job) (*workspace.Workspace, func(), error) {
	if !config.ValidName(job.Project) || !config.ValidName(model.Person(job.Submitter)) {
		return nil, nil, fmt.Errorf("invalid project name %q or name of who sent the job %q", job.Project, job.Submitter)
	}
	folder := model.WorkspaceName(job.Project, job.Submitter)
	// One more than can run: a sweep may hold one while it empties it.
	for lane := range a.cfg.MaxJobs + 1 {
		ws, err := workspace.Open(a.cfg.WorkRoot, folder, lane)
		if err != nil {
			return nil, nil, err
		}
		unlock, err := ws.Lock()
		if errors.Is(err, workspace.ErrLocked) {
			continue
		}
		return ws, unlock, err
	}
	return nil, nil, fmt.Errorf("every workspace of %s is in use", folder)
}

func (a *agent) fetchManifest(ctx context.Context, job model.Job, m *snapshot.Manifest) error {
	return a.retry(ctx, "fetch the snapshot", job.ID, fetchPatience, isMissing, func() error {
		*m = snapshot.Manifest{}
		return a.download(ctx, "GET", "/v1/agent/snapshots/"+url.PathEscape(job.SnapshotID), nil, func(r io.Reader) error { return decode(r, m) })
	})
}

// fetchContents gets contents in one stream, or in a few if they are very many,
// and passes them to save as they arrive. After an interruption it asks only for
// those that did not arrive.
func (a *agent) fetchContents(ctx context.Context, job, snapshot string, shas []string, save func(string, io.Reader) error) error {
	final := func(err error) bool { return isMissing(err) || isRefused(err) }
	for len(shas) > 0 {
		err := a.retry(ctx, "fetch files", job, fetchPatience, final, func() error {
			n, err := a.fetchStream(ctx, snapshot, shas[:min(len(shas), api.MaxContents)], save)
			shas = shas[n:]
			if err != nil && n > 0 && !isLocal(err) && ctx.Err() == nil {
				a.logFailure("fetch files", job, err)
				return nil // some arrived: the wait starts from the beginning
			}
			return err
		})
		if err != nil {
			return pathless(err)
		}
	}
	return nil
}

// fetchStream returns how many contents, from the first, are saved.
func (a *agent) fetchStream(ctx context.Context, snapshot string, shas []string, save func(string, io.Reader) error) (n int, err error) {
	body, err := json.Marshal(api.ContentsRequest{Snapshot: snapshot, SHA256: shas})
	if err != nil {
		return 0, localError{err}
	}
	err = a.download(ctx, "POST", "/v1/agent/blobs", body, func(r io.Reader) error {
		return api.ReadContentsAhead(r, func(sha string, r io.Reader) error {
			if n == len(shas) || sha != shas[n] {
				return errors.New("the coordinator sent another file than the one asked for")
			}
			err := save(sha, r)
			if errors.Is(err, workspace.ErrHash) {
				return err // damaged on the way: another try may be good
			}
			if err != nil {
				return localError{err} // or of the stream, which then counts
			}
			n++
			return nil
		})
	})
	if err == nil && n == 0 {
		err = errors.New("the coordinator sent no files")
	}
	return n, err
}

// lose gives up an attempt whose lease belongs to nobody or somebody else: its
// job is killed and nothing more is delivered.
func (a *agent) lose(lease string) {
	a.mu.Lock()
	at := a.attempts[lease]
	first := at != nil && !at.lost
	if first {
		at.lost = true
	}
	a.mu.Unlock()
	if first {
		a.log.Info("lease lost, result dropped", "job", at.Job)
		at.drop()
	}
}

func (a *agent) isLost(at *attempt) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return at.lost
}

// forget ends an attempt that was delivered or lost.
func (a *agent) forget(at *attempt) {
	a.mu.Lock()
	delete(a.attempts, at.lease)
	a.mu.Unlock()
	a.tell()
	// If something stays, the next start delivers it again and is refused.
	if err := os.RemoveAll(at.dir); err != nil {
		a.log.Error("clean the spool", "job", at.Job, "err", pathless(err))
	}
}

// leaseName is what the store generates. Only such names become paths.
var leaseName = regexp.MustCompile(`^[0-9a-f]{32}$`)

// LoadSecrets reads KEY=value lines; empty ones and comments, which start with #,
// are skipped. A missing file means no secrets; one that other users can access
// is refused.
func LoadSecrets(path string) (map[string]string, error) {
	f, err := nowait.Open(path) // a job of this user can replace it
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("other users can access the secrets in %s (mode %04o): run chmod 600 %s", path, info.Mode().Perm(), path)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	secrets := map[string]string{}
	n := 0
	for line := range strings.Lines(string(b)) {
		n++
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		// The names travel: a piece of a value, such as a line of a key in
		// base64, must not pass for one.
		if !ok || !config.ValidSecretName(key) {
			// Without the line itself, which can hold a secret.
			return nil, fmt.Errorf("%s:%d: not a KEY=value line with a KEY of A-Z, 0-9 and _", path, n)
		}
		secrets[key] = value
	}
	return secrets, nil
}

func secretsFile(dir, project string) string { return filepath.Join(dir, project+".env") }

// PickSecrets reads the named secrets of a project. All of them must be there.
func PickSecrets(dir, project string, names []string) (map[string]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	path := secretsFile(dir, project)
	all, err := LoadSecrets(path)
	if err != nil {
		return nil, err
	}
	picked := map[string]string{}
	var missing []string
	for _, name := range names {
		value, ok := all[name]
		if !ok {
			missing = append(missing, name)
		}
		picked[name] = value
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("secret %s missing: add it to %s as a KEY=value line, mode 600", strings.Join(missing, ", "), path)
	}
	return picked, nil
}

// secretNames lists the secrets of each project. A file that cannot be used
// counts as missing and is in the error.
func secretNames(dir string) (map[string][]string, error) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	errs := []error{err}
	names := map[string][]string{}
	for _, f := range files {
		project, ok := strings.CutSuffix(f.Name(), ".env")
		if !ok || !config.ValidName(project) {
			continue
		}
		secrets, err := LoadSecrets(secretsFile(dir, project))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		names[project] = slices.Sorted(maps.Keys(secrets))
	}
	return names, errors.Join(errs...)
}

func diskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
