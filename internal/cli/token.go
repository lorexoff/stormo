package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/server"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// durationFlag is a flag for what parseDuration takes.
func durationFlag(fl *flag.FlagSet, name string, d *time.Duration) {
	fl.Var(&heardFlag{set: func(s string) (err error) {
		*d, err = parseDuration(s)
		return err
	}}, name, "")
}

// heardFlag is a flag that can say what it was given: a service file is written
// from that. One made with FlagSet.Func says nothing.
type heardFlag struct {
	set  func(string) error
	text string
}

func (f *heardFlag) String() string { return f.text }

func (f *heardFlag) Set(s string) error {
	f.text = s
	return f.set(s)
}

// parseDuration takes what time.ParseDuration takes, and days. The least is a
// second.
func parseDuration(s string) (d time.Duration, err error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		var n uint64
		n, err = strconv.ParseUint(days, 10, 12) // ten years are fewer
		d = time.Duration(n) * 24 * time.Hour    //nolint:gosec // G115: 12 bits
	} else {
		d, err = time.ParseDuration(s)
	}
	if err != nil || d < time.Second {
		return 0, errors.New("not a duration such as 12h or 90d")
	}
	return d, nil
}

// outFile is the private file that a command writes a secret to, "" for none. It
// appears once complete.
type outFile struct {
	path string
	tmp  *os.File
}

// newOut makes sure that the file can be written, before a secret that is shown
// once is asked for. Call discard at the end.
func newOut(path string) (*outFile, error) {
	o := &outFile{path: path}
	if path == "" {
		return o, nil
	}
	info, err := os.Stat(path) //nolint:gosec // G703: the user names the file
	switch {
	case err == nil && info.IsDir():
		return nil, fmt.Errorf("--out %s is a directory", path)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil { //nolint:gosec // G703: the user names the file
		return nil, err
	}
	o.tmp, err = os.CreateTemp(filepath.Dir(path), ".stormo-access-*") // mode 0600
	return o, err
}

func (o *outFile) discard() {
	if o.tmp != nil {
		_ = o.tmp.Close()
		_ = os.Remove(o.tmp.Name()) //nolint:gosec // G703: the user names the file
	}
}

// deliver prints an access string, or writes it to the file, and says what it is
// for. again is what to do if that fails.
func (a *App) deliver(o *outFile, access, what, next, again string) int {
	access = plain(access) // it comes from the coordinator
	if o.tmp == nil {
		_, _ = fmt.Fprintln(a.Stdout, access)
		a.notice("%s", next)
		return model.ExitOK
	}
	_, err := o.tmp.WriteString(access + "\n")
	if err = errors.Join(err, o.tmp.Sync(), o.tmp.Close()); err == nil {
		err = os.Rename(o.tmp.Name(), o.path) //nolint:gosec // G703: the user names the file
	}
	if err != nil {
		return a.fail(model.ExitInfra, fmt.Errorf("the access string was not saved, %s: %w", again, err))
	}
	a.notice("access string of %s written to %s, %s", what, o.path, next)
	return model.ExitOK
}

func (a *App) tokenCreate(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	role := fl.String("role", "", "")
	out := fl.String("out", "", "")
	data := fl.String("data", "", "")
	var validity time.Duration
	durationFlag(fl, "expires", &validity)
	pos, code, done := a.parse(fl, args, 1)
	if done {
		return code
	}
	if !model.Role(*role).Valid() {
		return a.wrongUsage("--role must be admin, user or viewer", help(name))
	}
	var c *client
	if *data == "" {
		var ok bool
		if c, ok = a.client(); !ok {
			return model.ExitConfig
		}
	}
	o, err := newOut(*out)
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	defer o.discard()

	var access string
	if *data != "" {
		if access, err = recoverAccess(ctx, *data, pos[0], model.Role(*role), validity); err != nil {
			return a.fail(model.ExitConfig, err)
		}
	} else {
		var res api.TokenResponse
		req := api.TokenRequest{Name: pos[0], Role: model.Role(*role), Seconds: int64(validity / time.Second)}
		if err := c.call(ctx, callLimit, "POST", "/v1/tokens", req, &res); err != nil {
			var lost *noAnswer
			if errors.As(err, &lost) && !notSent(err) {
				err = fmt.Errorf("%w; it may exist all the same: look with \"stormo token list\", then revoke it and choose another name", err)
			}
			return a.fail(exitCode(err), err)
		}
		access = res.Access
	}
	if parsed, err := tlsid.ParseAccess(access); err == nil {
		a.noticeLoopback(parsed.Host)
	}
	code = a.deliver(o, access, pos[0], "not shown again: who gets it gives it to \"stormo connect -\"",
		"revoke "+pos[0]+" and create another one")
	// The first access of another person is when a common node beside the
	// coordinator becomes a danger.
	if person := model.Person(pos[0]); model.Role(*role).Allows(model.RoleUser) && person != model.LocalAccess && a.besideCoordinator() {
		file, _ := a.coordinatorAccess()
		here := *data != "" && a.absolute(*data) == filepath.Dir(file)
		if c != nil {
			own, err := a.ownCoordinator()
			here = err != nil || sameCoordinator(c.cfg, own)
		}
		if me := a.sender(ctx); here && me != person {
			a.warnOpen(me)
		}
	}
	return code
}

// recoverAccess creates an access in the data directory of a coordinator on this
// machine, without asking it.
func recoverAccess(ctx context.Context, data, name string, role model.Role, validity time.Duration) (string, error) {
	b, err := readPrivate(filepath.Join(data, accessName))
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s is not the data directory of a coordinator that has started: see --data of \"stormo server\"", data)
	}
	if err != nil {
		return "", err
	}
	access, err := tlsid.ParseAccess(string(b))
	if err != nil {
		return "", fmt.Errorf("%s: %w", filepath.Join(data, accessName), err)
	}
	access.Secret, err = server.Recover(ctx, data, name, role, validity, time.Now)
	return access.String(), err
}

func (a *App) tokenRevoke(ctx context.Context, name string, args []string) int {
	pos, code, done := a.parse(flags(name), args, 1)
	if done {
		return code
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	var gone api.RevokeResponse
	if err := c.call(ctx, callLimit, "DELETE", "/v1/tokens/"+url.PathEscape(pos[0]), nil, &gone); err != nil {
		return a.fail(exitCode(err), err)
	}
	scrub(&gone)
	if gone.Jobs == nil {
		a.notice("the coordinator is of an earlier version: the unfinished jobs of %s go on", pos[0])
	}
	fmt.Fprintf(a.Stdout, "access %s: revoked\n", pos[0])
	for _, id := range gone.Jobs {
		fmt.Fprintf(a.Stdout, "job %s: cancelled\n", id)
	}
	if len(gone.Others) > 0 {
		a.notice("%s still has %s", plain(model.Person(pos[0])), strings.Join(gone.Others, ", "))
	}
	for _, id := range gone.Nodes {
		if len(gone.Others) > 0 { // the computer of somebody who is still there
			a.notice("node %s takes only jobs of names that have no valid access any more; to choose others, on that computer: stormo agent only NAMES", id)
			continue
		}
		a.notice("node %s takes only jobs of names that have no valid access any more: stormo node remove %s", id, id)
	}
	if gone.Invitations > 0 {
		a.notice("%d invitations of nodes that nobody had used were taken back too: for a node that is still to join, \"stormo node enroll <name>\" again",
			gone.Invitations)
	}
	if last := gone.LastAdmin; last != nil {
		a.notice("every admin left expires: the last is access %s, on %s. Before that, make one that does not: stormo token create <name> --role admin",
			last.Name, last.Expires.Local().Format("2006-01-02 15:04"))
	}
	return model.ExitOK
}

func (a *App) tokenList(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	fl.BoolVar(&a.json, "json", a.json, "")
	if _, code, done := a.parse(fl, args, 0); done {
		return code
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	var list api.TokenList
	if err := c.call(ctx, callLimit, "GET", "/v1/tokens", nil, &list); err != nil {
		return a.fail(exitCode(err), err)
	}
	scrub(&list)
	if a.json {
		a.writeJSON(list)
		return model.ExitOK
	}
	when := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return t.Local().Format("2006-01-02 15:04")
	}
	w := tabwriter.NewWriter(a.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tROLE\tSTATE\tCREATED\tEXPIRES\tLAST USED")
	for _, t := range list.Tokens {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", t.Name, t.Role, t.State, when(t.Created), when(t.Expires), when(t.LastUsed))
	}
	_ = w.Flush() // nobody to tell
	return model.ExitOK
}

// plain is a text of the coordinator as a part of one line.
func plain(s string) string { return model.OneLine(s, math.MaxInt) }

// scrub makes every text of an answer of the coordinator plain, also for --json:
// an earlier one passes on what the nodes say as it is.
func scrub(answer any) { model.Clean(answer, math.MaxInt, math.MaxInt) }

// plainJob is scrub for the parts of a job that are printed within a line. The
// rest stays: a command can have more lines, and results cleans what it prints of it.
func plainJob(j *model.Job) {
	for _, s := range []*string{&j.ID, &j.Project, &j.Name, &j.SnapshotID, &j.NodeID, &j.WaitReason, &j.Submitter, &j.Outcome.Stage} {
		*s = plain(*s)
	}
	j.State, j.Wait = model.JobState(plain(string(j.State))), model.WaitClass(plain(string(j.Wait)))
}
