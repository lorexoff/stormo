package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/service"
	"github.com/lorexoff/stormo/internal/store"
	"github.com/lorexoff/stormo/internal/update"
)

// Changed by tests only.
var (
	updateUser   = os.Geteuid
	updateEvery  = 200 * time.Millisecond // between two looks at a service
	serverLimit  = 10 * time.Minute       // for the new coordinator to be ready, its database updated
	agentLimit   = time.Minute            // for the coordinator to accept the new agent
	agentSilence = 10 * time.Second       // for an agent that has just started to tell its state
)

const updateByHand = "docs/operations.md, \"Going back by hand\", says how to go back"

// updater is one "stormo update" that changes something.
type updater struct {
	*App
	m        service.Manager
	program  *update.Program
	to       string // the version that has to run
	replaced bool   // this run put the program of to in its place

	database string // of the server, if that is restarted with another program
	schema   int    // of that before the update
	beats    bool   // the coordinator accepted the agent just before
}

func (a *App) update(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	check, now := fl.Bool("check", false, ""), fl.Bool("now", false, "")
	folder := fl.String("from", "", "")
	limit := a.waitFlag(fl)
	pos, code, done := a.parse(fl, args, optional)
	if done {
		return code
	}
	if err := limit(); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	if os.Getenv("STORMO_JOB") != "" && !*check {
		// The restart of the agent would end the job, and this command with it.
		return a.fail(model.ExitConfig, errors.New("this is a job of Stormo, which an update would end halfway: "+
			"run \"stormo update\" on that computer, not in a job"))
	}
	called, err := serviceExecutable()
	var started os.FileInfo
	if err == nil {
		started, err = os.Stat(called) //nolint:gosec // G703: our own program
	}
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	// The version that was linked in: what "go install" makes says that of a
	// release too, and is not one.
	released := update.IsRelease(a.Version)
	if !released && !*check {
		return a.fail(model.ExitConfig, fmt.Errorf("this program was not installed from a release (it is %s): "+
			"update it the way you installed it, see docs/install.md", a.release()))
	}
	root := updateUser() == 0
	u := &updater{App: a}
	if !root {
		if u.m, err = a.serviceManager(); err != nil {
			return a.fail(model.ExitConfig, err)
		}
	}

	from := a.absolute(*folder)
	again := func(version string) string {
		words := []string{"stormo", "update", version}
		if from != "" {
			words = append(words, "--from", from)
		}
		return shellLine(words...)
	}
	switch {
	case len(pos) == 1:
		u.to = pos[0]
	case root && os.Getenv("SUDO_UID") != "":
		// The home of root is not that of the client or node, so it does not know.
		return a.fail(model.ExitConfig, errors.New("with sudo, name the version: \"stormo update\" without sudo says the whole command"))
	case !root && u.coordinatorHere():
	default:
		if u.to, err = a.coordinatorVersion(ctx); err != nil {
			return a.fail(model.ExitInfra, err)
		}
		if released && u.to != "" && update.Compare(u.to, a.Version) < 0 {
			a.notice("this program is %s, newer than the coordinator, %s: nothing to do here. "+
				"On the computer of the coordinator: stormo update", a.Version, u.to)
			return model.ExitOK
		}
	}
	var r *update.Release
	if u.to != a.Version || *check {
		if r, err = update.Find(ctx, u.to, from); err != nil {
			return a.fail(update.ExitCode(err), err)
		}
		u.to = r.Version
		a.notice("%s, signed by the maintainer (key %s), for %s/%s", r.Version, r.Key, runtime.GOOS, runtime.GOARCH)
		if released && len(pos) == 0 && update.Compare(u.to, a.Version) < 0 {
			a.notice("this program is %s, newer than that: nothing to do. To go back: %s", a.Version, again(u.to))
			return model.ExitOK
		}
	}
	replace := u.to != a.Version
	if *check {
		switch {
		case !released:
			a.notice("this program is %s, not from a release: \"stormo update\" does not replace it", a.release())
		case replace:
			a.notice("this program is %s: to replace it: %s", a.Version, again(u.to))
		default:
			a.notice("this program is %s: nothing to replace", a.Version)
		}
		if released && !replace && !root {
			roles, _ := u.services(ctx, called, false, func(string, ...any) {})
			for _, role := range roles {
				a.notice("the %s runs another version, %s: \"stormo update\" restarts it", roleName(role), runningVersion(a.Home, role))
			}
		}
		return model.ExitOK
	}

	open := update.Lock
	if replace {
		open = update.Open
	}
	u.program, err = open(called)
	if errors.Is(err, fs.ErrPermission) && !root {
		words := []string{"sudo", called, "update", u.to}
		if from != "" {
			words = append(words, "--from", from)
		}
		err = fmt.Errorf("%w. Run: %s\nIt only replaces the program; then, as yourself, to restart its services: %s",
			err, shellLine(words...), again(u.to))
	}
	if err != nil {
		return a.fail(update.ExitCode(err), err)
	}
	defer u.program.Close()
	// Another update may have ended just before the lock.
	if present, err := os.Stat(called); err != nil || !os.SameFile(started, present) { //nolint:gosec // G703: our own program
		return a.fail(model.ExitInfra, errors.New("the program was replaced while this command started: run it again"))
	}
	if replace && update.Compare(u.to, a.Version) < 0 {
		a.notice("going back from %s to %s", a.Version, u.to)
	}
	if root {
		return u.asRoot(ctx, r, replace, again(u.to))
	}

	roles, err := u.services(ctx, called, replace, a.notice)
	if err != nil {
		return a.fail(model.ExitInfra, err)
	}
	server := slices.Contains(roles, "server")
	if server && replace {
		// Without it, a release that changes the database could not be taken back.
		if err := u.findDatabase(); err != nil {
			return a.fail(model.ExitConfig, fmt.Errorf("the database of the coordinator is not where %s says: %w\nNothing was changed. "+
				"Install the service again with its options: stormo service install server", u.m.Path("server"), err))
		}
	}
	if replace {
		if err := u.program.Fetch(ctx, r); err != nil {
			return a.fail(update.ExitCode(err), unchanged(err))
		}
	} else if len(roles) == 0 {
		a.notice("this program is %s: nothing to do", a.Version)
		_ = os.Remove(u.restartingPath()) // what it named runs, or a person stopped it
		u.sayByHand()
		return model.ExitOK
	}
	var hold *live.Hold
	if slices.Contains(roles, "agent") {
		hold, err = live.TakeHold(a.Home)
		switch {
		case err == nil:
			defer hold.Free()
		case *now: // the restart ends the job that keeps it, too
			a.notice("the agent goes on taking jobs until its restart: %v", err)
		case errors.Is(err, live.ErrHeld):
			return a.fail(model.ExitConfig, unchanged(err))
		default:
			return a.fail(model.ExitInfra, unchanged(err))
		}
	}
	a.began = time.Now() // --wait-limit is for the jobs, not for the download
	idle := func(state string) (int, error) {
		if hold == nil || *now {
			return model.ExitOK, nil
		}
		return u.waitIdle(ctx, hold, state)
	}
	if code, err := idle("Nothing was changed, and the node takes jobs again"); err != nil {
		return a.fail(code, err)
	}
	if ctx.Err() != nil {
		return a.fail(model.ExitInfra, errors.New("interrupted: nothing was changed"))
	}

	// From here on to stop would leave a service down, or a program that nobody has
	// tried.
	told := context.AfterFunc(ctx, func() { a.notice("it is too late to stop: this ends by itself in a few minutes") })
	defer told()
	ctx = context.WithoutCancel(ctx)
	if s, err := live.ReadAgent(a.Home); err == nil {
		u.beats = s.Alive() && time.Since(s.Heartbeat) < time.Minute
	}
	if replace {
		if err := u.program.Replace(); err != nil {
			return a.fail(model.ExitInfra, unchanged(err))
		}
		u.replaced = true
		a.notice("%s replaced; the one before is %s", a.Version, u.program.Previous)
	}
	defer u.keepUp(ctx, roles)()

	if server {
		a.notice("restarting the coordinator; the jobs on the nodes go on meanwhile")
		if err := u.restart(ctx, "server", u.to); err != nil {
			if err := u.serverFailed(ctx, err); err != nil {
				return a.fail(model.ExitInfra, err)
			}
		}
		a.notice("the coordinator runs %s", u.to)
	}
	if slices.Contains(roles, "agent") {
		// Asked again: a restart of the coordinator takes time.
		if code, err := idle("The program is " + u.to + ", and the agent still runs the one before: run \"stormo update " + u.to + "\" again"); err != nil {
			return a.fail(code, err)
		}
		a.notice("restarting the agent")
		if err := u.restart(ctx, "agent", u.to); err != nil {
			return a.fail(model.ExitInfra, u.agentFailed(ctx, err, server))
		}
		if u.beats {
			a.notice("the agent runs %s and the coordinator accepts it", u.to)
		} else {
			a.notice("the agent runs %s. Whether the coordinator accepts it was not known before either: stormo doctor", u.to)
		}
	}
	u.sayByHand()
	if server {
		_, _ = fmt.Fprintln(a.Stderr, "next: update the other computers: stormo status says which")
	}
	return model.ExitOK
}

// asRoot only replaces the program: the services and the home are of a user.
func (u *updater) asRoot(ctx context.Context, r *update.Release, replace bool, again string) int {
	if replace {
		err := u.program.Fetch(ctx, r)
		if err == nil {
			err = u.program.Replace()
		}
		if err != nil {
			return u.fail(update.ExitCode(err), unchanged(err))
		}
		u.notice("%s replaced; the one before is %s", u.Version, u.program.Previous)
	} else {
		u.notice("this program is %s: nothing to replace", u.to)
	}
	_, _ = fmt.Fprintf(u.Stderr, "next: as the user of the services, if there are any, without sudo: %s\n", again)
	return model.ExitOK
}

// unchanged is for an error before anything was changed.
func unchanged(err error) error {
	if strings.Contains(err.Error(), "nothing was changed") {
		return err
	}
	return fmt.Errorf("%w: nothing was changed", err)
}

func roleName(role string) string {
	if role == "server" {
		return "coordinator"
	}
	return role
}

// coordinatorHere says whether this is the computer of the coordinator of this
// home, which goes to the latest release and not to what the coordinator runs.
func (u *updater) coordinatorHere() bool {
	if u.m.Installed("server") && u.ownService(u.m, "server") == nil {
		return true
	}
	s, err := live.ReadServer(u.Home)
	return err == nil && s.Alive()
}

// coordinatorVersion is the version of the coordinator that this computer uses, or
// "" if it uses none.
func (a *App) coordinatorVersion(ctx context.Context) (string, error) {
	_, noClient := os.Lstat(a.configPath())
	_, noNode := os.Lstat(a.agentConfigPath())
	if errors.Is(noClient, fs.ErrNotExist) && errors.Is(noNode, fs.ErrNotExist) {
		return "", nil
	}
	version, why := "", error(nil)
	if noClient == nil {
		var cfg userConfig
		var c *client
		if cfg, why = a.loadConfig(); why == nil {
			c, why = a.newClient(cfg, a.configPath())
		}
		if why == nil {
			var st api.Status
			why = c.call(ctx, callLimit, "GET", "/v1/status", nil, &st)
			version = st.Version
			var no *refusal
			if errors.As(why, &no) {
				version = no.version // one of another protocol says it all the same
			}
		}
	}
	if s, err := live.ReadAgent(a.Home); version == "" && noNode == nil && err == nil && s.Alive() {
		version = s.Coordinator // the token of a node opens nothing that tells it
		if update.IsRelease(version) && !newerThan(version, a.Version) && time.Since(s.Heartbeat) > time.Minute {
			version, why = "", fmt.Errorf("it has not accepted the agent since %s, when it was %s", s.Heartbeat.Format(time.DateTime), version)
		}
	}
	if update.IsRelease(version) {
		return version, nil
	}
	const choose = "; to choose one: stormo update VERSION, the one that \"stormo version\" says on the computer of the coordinator"
	switch {
	case version != "":
		return "", fmt.Errorf("the coordinator runs %s, which is not a release%s", model.OneLine(version, 64), choose)
	case why != nil:
		return "", fmt.Errorf("the coordinator does not say its version%s\n%w", choose, why)
	}
	return "", errors.New("the coordinator does not say its version" + choose)
}

// newerThan is false also if own is not of a release.
func newerThan(version, own string) bool {
	return update.IsRelease(own) && update.Compare(version, own) > 0
}

// services are the roles to restart: the services of this home that run, and run
// this very program, but another version of it. If the program is about to be
// replaced it is all of them. say is told of those that are left alone. The error
// is for one that runs and that the service manager does not see.
func (u *updater) services(ctx context.Context, program string, replace bool, say func(string, ...any)) (roles []string, err error) {
	ours, err := os.Stat(program) //nolint:gosec // G703: our own program
	if err != nil {
		return nil, err
	}
	cut, _ := nowait.ReadFile(u.restartingPath())
	for _, role := range service.Roles {
		if !u.m.Installed(role) {
			continue
		}
		if u.ownService(u.m, role) != nil {
			home, _ := u.installedService(u.m, role)
			say("the %s service is of another Stormo home and is left alone: %s", role, home)
			continue
		}
		runs := u.m.Runs(role)
		if theirs, err := os.Stat(runs); err != nil || !os.SameFile(ours, theirs) { //nolint:gosec // G703: read from our own service file
			say("the %s service runs another program and is left alone: %s", role, runs)
			continue
		}
		// One that an update stopped, and did not live to start again, is to run.
		if err := u.m.Check(ctx, role); err != nil {
			// Such as systemctl without the bus of the user, in cron or after su.
			if p := u.process(role); p.Alive() {
				return nil, fmt.Errorf("process %d is the %s of this home, but its service does not run, or cannot be seen from here: %w\n"+
					"Nothing was changed. If you started it by hand, stop it first; else run this in a session of your own on that computer", p.PID, roleName(role), err)
			}
			if !slices.Contains(strings.Fields(string(cut)), role) {
				say("the %s service does not run, and stays so", role)
				continue
			}
		}
		if replace || runningVersion(u.Home, role) != u.to {
			roles = append(roles, role)
		}
	}
	return roles, nil
}

// sayByHand names what runs an older program and is no service: only a person can
// restart it.
func (u *updater) sayByHand() {
	for _, role := range service.Roles {
		p := u.process(role)
		if !u.m.Installed(role) && p.Alive() && p.Version != u.to {
			u.notice("process %d is \"stormo %s\" %s, started by hand: stop it and start it again to have %s", p.PID, role, p.Version, u.to)
		}
	}
}

func (a *App) restartingPath() string { return filepath.Join(a.Home, "run", "restarting") }

// keepUp writes which services are to run, for the next update if this one is
// killed when launchd has stopped one and not started it. done takes it away, when
// all of them run.
func (u *updater) keepUp(ctx context.Context, roles []string) (done func()) {
	if len(roles) == 0 {
		return func() {}
	}
	path := u.restartingPath()
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = archive.WriteAtomic(path, 0o600, func(w io.Writer) error {
			_, err := io.WriteString(w, strings.Join(roles, " "))
			return err
		})
	}
	if err != nil {
		u.notice("if this command is killed, look at \"stormo service status\": %v", err)
	}
	return func() {
		if !slices.ContainsFunc(roles, func(role string) bool { return !u.m.Running(ctx, role) }) {
			_ = os.Remove(path)
		}
	}
}

// waitIdle waits until the agent has no jobs and takes none, up to --wait-limit.
// state is how things are if it does not come to that.
func (u *updater) waitIdle(ctx context.Context, hold *live.Hold, state string) (code int, err error) {
	const force = "stormo update --now does not wait: it stops the jobs, and they start again"
	said := "waiting for the agent, which does not say which jobs it has"
	for start := time.Now(); ; {
		s, err := live.ReadAgent(u.Home)
		waits, busy := "", "waiting for "
		if s.Jobs > 0 {
			busy += model.Count(s.Jobs, "job") + " of this node, and for "
		}
		switch {
		case (err != nil || !s.Alive()) && !u.m.Running(ctx, "agent"):
			return model.ExitOK, nil // an update that was cut had stopped it
		case err != nil || !s.Alive():
			if time.Since(start) >= agentSilence {
				return model.ExitConfig, fmt.Errorf("the agent that runs does not say which jobs it has, as one before %s does not. %s. %s", firstUpdate, state, force)
			}
		case s.Idle(hold):
			return model.ExitOK, nil
		case s.Held == hold.ID:
			waits = "waiting for " + model.Count(s.Jobs, "job") + " of this node"
		case time.Since(s.Heartbeat) > time.Minute && time.Since(s.Started) > time.Minute:
			waits = busy + "the agent, which cannot say that it takes no more jobs while the coordinator does not answer it"
		default:
			waits = busy + "the agent to take no more jobs, which can last half a minute"
		}
		if waits != "" && waits != said {
			said = waits
			u.notice("%s (%s)", waits, force)
		}
		if u.late() {
			return model.ExitRunning, fmt.Errorf("the time of --wait-limit is over, %s. %s. %s", strings.Replace(said, "waiting", "still waiting", 1), state, force)
		}
		if !sleep(ctx, updateEvery) {
			return model.ExitInfra, fmt.Errorf("interrupted. %s", state)
		}
	}
}

// findDatabase looks where the server keeps its database, and which version its
// tables have.
func (u *updater) findDatabase() error {
	args, ok := u.m.Args("server")
	fl, f := u.serverFlags("server")
	if !ok {
		return errors.New("its line of the program was changed by hand")
	}
	if err := fl.Parse(args); err != nil {
		return err
	}
	if !filepath.IsAbs(f.data) {
		return errors.New("--data is not a whole path")
	}
	u.database = filepath.Join(f.data, "stormo.db")
	var err error
	u.schema, err = store.Schema(u.database)
	return err
}

// restart starts a service again and returns when it does its work with version.
// The error tells the end of its log.
func (u *updater) restart(ctx context.Context, role, version string) error {
	_, log := u.installedService(u.m, role)
	var since int64
	if info, err := os.Stat(log); err == nil { //nolint:gosec // G703: read from our own service file
		since = info.Size()
	}
	before := u.process(role).PID
	err := u.m.Restart(ctx, role, log)
	if err != nil && !u.m.Running(ctx, role) {
		// launchd at times refuses to load what it has just unloaded, and then nothing
		// would start the service again.
		err = u.m.Restart(ctx, role, log)
	}
	if err != nil {
		return err
	}
	limit := serverLimit
	if role == "agent" {
		limit = agentLimit
	}
	start := time.Now()
	for pause, told := updateEvery, false; ; pause = min(2*pause, 10*updateEvery) {
		missing := u.missing(role, version, before)
		if missing == "" {
			return nil
		}
		passed := time.Since(start)
		if err := u.m.Check(ctx, role); err != nil {
			missing = "it has ended"
		} else if passed < limit {
			if !told && passed > 15*time.Second && role == "server" {
				told = true
				u.notice("still waiting: a coordinator with a large database can need minutes (%s at most)", limit)
			}
			sleep(ctx, pause)
			continue
		}
		return fmt.Errorf("after %s %s. Its log is %s%s", passed.Round(time.Second), missing, log, service.LastLines(log, since))
	}
}

// process is the last one of a role that told its state, without a PID if unknown.
func (u *updater) process(role string) live.Process {
	if role == "server" {
		s, _ := live.ReadServer(u.Home)
		return s.Process
	}
	s, _ := live.ReadAgent(u.Home)
	return s.Process
}

// missing is what a restarted service does not do yet, or "". before is the
// process that was there: its state stays until the new one writes.
func (u *updater) missing(role, version string, before int) string {
	if role == "server" {
		s, err := live.ReadServer(u.Home)
		switch {
		case err != nil || !s.Alive() || s.PID == before || s.Version != version:
			return "it does not say that it runs " + version
		case !s.Ready:
			return "it is not ready"
		}
		return ""
	}
	s, err := live.ReadAgent(u.Home)
	switch {
	case err != nil || !s.Alive() || s.PID == before || s.Version != version:
		return "it does not say that it runs " + version
	case u.beats && s.Heartbeat.IsZero():
		why := "the coordinator has not accepted it"
		if serviceOS == "darwin" {
			why += " (macOS can want a permission for each new program: System Settings, Privacy & Security, Local Network)"
		}
		return why
	}
	return ""
}

// serverFailed puts things back after a coordinator that did not come up. It
// returns nil if it has come up after all.
func (u *updater) serverFailed(ctx context.Context, cause error) error {
	if u.missing("server", u.to, 0) == "" {
		return nil // just now
	}
	if !u.replaced {
		return fmt.Errorf("the coordinator does not work with %s: %w\nThis command did not replace the program, so it puts nothing back: %s", u.to, cause, updateByHand)
	}
	u.notice("the coordinator does not work with %s: %v", u.to, cause)
	if err := u.m.Stop(ctx, "server"); err != nil {
		return fmt.Errorf("the coordinator cannot be stopped, so nothing was put back and %s stays: %w\n%s", u.to, err, updateByHand)
	}
	aside, err := u.putDatabaseBack()
	what := "the database, which " + u.Version + " cannot read any more, could not be put back"
	if err == nil {
		// The database first: if all ends here, the new program finds the old
		// database and migrates it again. The old one could not read the new.
		err = u.program.PutBack()
		what = "the program could not be put back"
	}
	if err != nil {
		u.notice("%s: %v. So %s stays, and is started again", what, err, u.to)
		if err := u.restart(ctx, "server", u.to); err != nil {
			return fmt.Errorf("the coordinator still does not work with %s: %w\n%s", u.to, err, updateByHand)
		}
		return nil
	}
	if aside != "" {
		u.notice("the database is that of before the update again, with nothing lost; the one that %s had changed is %s", u.to, aside)
	}
	return u.back(ctx, "server")
}

// putDatabaseBack undoes the migration of a server that is stopped, if the program
// of before cannot use the database any more. An error means that this has to be
// left to a person.
func (u *updater) putDatabaseBack() (aside string, err error) {
	now, err := store.Schema(u.database)
	if err != nil {
		return "", err
	}
	if now <= store.Known() {
		return "", nil
	}
	// A server says its version just before it lets the first request in.
	s, err := live.ReadServer(u.Home)
	if err != nil {
		return "", fmt.Errorf("nobody knows whether %s has already written in it: %w", u.to, err)
	}
	if s.Version == u.to {
		return "", fmt.Errorf("%s may have already written in it, and that would be lost", u.to)
	}
	unlock, err := platform.TryLock(filepath.Join(filepath.Dir(u.database), "lock"))
	if err != nil {
		return "", fmt.Errorf("another coordinator uses it: %w", err)
	}
	defer unlock()
	return store.PutBack(u.database, u.schema)
}

// back starts a service with the program of before, which is in its place again.
// It always returns an error: the update has failed.
func (u *updater) back(ctx context.Context, role string) error {
	if err := u.restart(ctx, role, u.Version); err != nil {
		return fmt.Errorf("the program is %s again, but the %s does not work with it either: %w\nWhen the cause is gone: stormo service restart %s",
			u.Version, roleName(role), err, role)
	}
	return fmt.Errorf("%s was not kept: the program is %s again, and the %s works with it", u.to, u.Version, roleName(role))
}

// agentFailed is serverFailed for the agent. A coordinator that works with the new
// program keeps it.
func (u *updater) agentFailed(ctx context.Context, cause error, server bool) error {
	cause = fmt.Errorf("the agent does not work with %s: %w", u.to, cause)
	switch {
	case server:
		return fmt.Errorf("the coordinator runs %s and keeps it; %w", u.to, cause)
	case !u.replaced:
		return fmt.Errorf("%w\nThis command did not replace the program, so it puts nothing back: %s", cause, updateByHand)
	}
	u.notice("%v", cause)
	if err := u.program.PutBack(); err != nil {
		return fmt.Errorf("nothing could be put back, and %s stays: %w", u.to, err)
	}
	return u.back(ctx, "agent")
}
