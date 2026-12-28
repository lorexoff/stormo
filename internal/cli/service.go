package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/service"
)

// shellLimit is how long the login shell has to tell its PATH.
const shellLimit = 5 * time.Second

// Changed by tests only.
var (
	serviceOS         = runtime.GOOS
	serviceExecutable = invoked
	serviceTemp       = service.TempDirs
	serviceSettle     = 3 * time.Second
)

// invoked is the path this program was called with, if that leads to it: on
// Linux os.Executable has followed the links, which a service must keep.
func invoked() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	called, err := exec.LookPath(os.Args[0])
	if err != nil {
		return exe, nil //nolint:nilerr // the resolved one works too
	}
	a, errA := os.Stat(called) //nolint:gosec // G703: only compared with our own file
	b, errB := os.Stat(exe)
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		return exe, nil
	}
	return filepath.Abs(called)
}

func (a *App) serviceManager() (service.Manager, error) {
	userHome, err := os.UserHomeDir()
	return service.Manager{OS: serviceOS, UserHome: userHome, UID: os.Getuid(), Settle: serviceSettle}, err
}

// installedService returns the Stormo home and the log of an installed service.
// A file that does not tell is taken as of this home.
func (a *App) installedService(m service.Manager, role string) (home, log string) {
	if log = m.Log(role); log == "" {
		return a.Home, a.serviceLog(role)
	}
	return filepath.Dir(filepath.Dir(log)), log // <home>/logs/<role>.log
}

// ownService refuses to touch the service of a role that another home installed:
// there is one for each user.
func (a *App) ownService(m service.Manager, role string) error {
	if !m.Installed(role) {
		return nil
	}
	home, _ := a.installedService(m, role)
	here, errHere := os.Stat(a.Home)
	there, errThere := os.Stat(home) //nolint:gosec // G703: read from our own service file
	if filepath.Clean(a.Home) == home || errHere == nil && errThere == nil && os.SameFile(here, there) {
		return nil
	}
	return fmt.Errorf("the %s service of this user belongs to another Stormo home, %s: "+
		"to replace or remove it, run this again with STORMO_HOME=%s", role, home, home)
}

// stopService says how to stop an agent that is the service of this home, for a
// command that needs it stopped, or "".
func (a *App) stopService() string {
	m, err := a.serviceManager()
	if err != nil || !m.Installed("agent") || a.ownService(m, "agent") != nil {
		return ""
	}
	return ". It is installed as a service: run \"stormo service uninstall agent\", then \"stormo agent --join -\" " +
		"and stop it with Ctrl-C once it has joined, then \"stormo service install agent\" with the arguments you used"
}

func (a *App) service(ctx context.Context, name string, args []string) int {
	// What follows "--" belongs to the program of the service.
	var extra []string
	dashed := slices.Index(args, "--")
	if dashed >= 0 {
		args, extra = args[:dashed], args[dashed+1:]
	}
	var pos []string
	fs := flags(name)
	for {
		if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(a.Stdout, help(name))
			return model.ExitOK
		} else if err != nil {
			return a.wrongUsage(err.Error(), help(name))
		}
		if fs.NArg() == 0 {
			break
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	verb, role := "", ""
	if len(pos) > 0 {
		verb = pos[0]
	}
	if len(pos) == 2 {
		role = pos[1]
	}
	switch {
	case verb == "status" && len(pos) == 1 && dashed < 0:
	case verb == "install" && slices.Contains(service.Roles, role):
	case (verb == "uninstall" || verb == "restart") && slices.Contains(service.Roles, role) && dashed < 0:
	default:
		return a.wrongUsage("", help(name))
	}
	if serviceOS != "darwin" && serviceOS != "linux" {
		return a.fail(model.ExitConfig, fmt.Errorf("services exist on macOS and Linux, not on %s", serviceOS))
	}
	m, err := a.serviceManager()
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	switch verb {
	case "status":
		for _, role := range service.Roles {
			running := false
			switch {
			case !m.Installed(role):
				_, _ = fmt.Fprintf(a.Stdout, "%s: not installed\n", role)
				continue
			case m.Running(ctx, role):
				running = true
				_, _ = fmt.Fprintf(a.Stdout, "%s: running\n", role)
			default:
				_, _ = fmt.Fprintf(a.Stdout, "%s: installed, not running\n", role)
			}
			home, log := a.installedService(m, role)
			_, _ = fmt.Fprintf(a.Stdout, "  file: %s\n  home: %s\n  log: %s\n", m.Path(role), home, log)
			if running {
				_, _ = fmt.Fprintf(a.Stdout, "  version: %s\n", runningVersion(home, role))
			}
		}
	case "uninstall":
		if err := a.ownService(m, role); err != nil {
			return a.fail(model.ExitConfig, err)
		}
		found, err := m.Uninstall(ctx, role)
		if err != nil {
			return a.fail(model.ExitInfra, err)
		}
		if found {
			a.notice("%s removed", m.Name(role))
		} else {
			a.notice("%s is not installed", m.Name(role))
		}
	case "install":
		return a.install(ctx, m, role, extra)
	case "restart":
		return a.restart(ctx, m, role)
	}
	return model.ExitOK
}

// runningVersion is what the process of a role says about itself. One that runs
// an earlier version says nothing, and what is left of another one does not count.
func runningVersion(home, role string) string {
	var p live.Process
	var err error
	if role == "server" {
		var s live.Server
		s, err = live.ReadServer(home)
		p = s.Process
	} else {
		var s live.Agent
		s, err = live.ReadAgent(home)
		p = s.Process
	}
	if err != nil || !p.Alive() || p.Version == "" {
		return "unknown (before " + firstUpdate + " it is not told)"
	}
	return p.Version
}

// restart starts the installed service again, as it was installed: installing it
// again would ask for all its options, and drop the forgotten ones.
func (a *App) restart(ctx context.Context, m service.Manager, role string) int {
	if os.Getuid() == 0 {
		return a.fail(model.ExitConfig, errors.New("a service is of your own user: run this without sudo"))
	}
	if !m.Installed(role) {
		return a.fail(model.ExitConfig, fmt.Errorf("the %s service is not installed: run \"stormo service install %s\"", role, role))
	}
	if err := a.ownService(m, role); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	if runs := m.Runs(role); runs != "" {
		called, err := serviceExecutable()
		if err != nil {
			return a.fail(model.ExitConfig, err)
		}
		there, errThere := os.Stat(runs) //nolint:gosec // G703: read from our own service file
		here, errHere := os.Stat(called) //nolint:gosec // G703: our own program
		switch {
		case errThere != nil:
			// Refused before the stop: nothing would start again.
			return a.fail(model.ExitConfig, fmt.Errorf("the service runs %s, which is not there any more: put the program "+
				"back there, or run \"stormo service install %s\" with its options, to have it run %s", runs, role, called))
		case errHere == nil && !os.SameFile(here, there):
			a.notice("the service runs %s, not the program of this command, %s: what starts can be another version",
				runs, called)
		}
	}
	_, log := a.installedService(m, role)
	if err := m.Restart(ctx, role, log); err != nil {
		return a.fail(model.ExitInfra, err)
	}
	a.notice("%s is running again: %s", m.Name(role), m.Path(role))
	return model.ExitOK
}

func (a *App) serviceLog(role string) string { return filepath.Join(a.Home, "logs", role+".log") }

func (a *App) install(ctx context.Context, m service.Manager, role string, args []string) int {
	if os.Getuid() == 0 {
		return a.fail(model.ExitConfig, errors.New("a service is installed for your own user: run this without sudo"))
	}
	if err := a.ownService(m, role); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	args, code, done := a.serviceArgs(role, args)
	if done {
		return code
	}
	program, err := serviceExecutable()
	if err == nil {
		program, err = service.Program(program, serviceTemp())
	}
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	spec := service.Spec{Role: role, Program: program, Args: args, Log: a.serviceLog(role), Env: a.serviceEnv(ctx, m.UserHome)}
	// Refused here, before anything is touched.
	if _, err := m.File(spec); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	if err := m.Install(ctx, spec); err != nil {
		return a.fail(model.ExitInfra, err)
	}
	a.notice("%s is running and starts by itself: %s", m.Name(role), m.Path(role))
	a.notice("log in %s", spec.Log)
	if m.OS == "linux" && !m.Lingers(ctx) {
		a.notice("it stops when you log out and does not start at boot until you run: loginctl enable-linger")
	}
	return model.ExitOK
}

// serviceArgs reads the arguments as the program itself will, and refuses what
// would only make it fail again and again. What it returns holds no secret, as
// the service file must not, and no path relative to the current folder, which
// is not the one of the service.
func (a *App) serviceArgs(role string, args []string) (out []string, code int, done bool) {
	refuse := func(err error) ([]string, int, bool) {
		return nil, a.fail(model.ExitConfig, fmt.Errorf("the service was not installed: %w", err)), true
	}
	const joinFirst = "an access string holds a secret and is never written in a service file: " +
		"run \"stormo agent --join -\" here once, stop it when it has joined, then install the service without --join"
	if slices.ContainsFunc(args, func(arg string) bool { return strings.Contains(arg, "stormo://") }) {
		return refuse(errors.New(joinFirst))
	}
	fl, server := a.serverFlags(role)
	check := func() error {
		if err := server.check(); err != nil || server.certFile == "" {
			return err
		}
		_, _, err := certificate(server.data, server.certFile, server.keyFile)
		return err
	}
	if role == "agent" {
		var agent *agentFlags
		fl, agent = a.agentFlags(role)
		check = func() error {
			if agent.join != "" {
				return errors.New(joinFirst)
			}
			if err := agent.check(); err != nil {
				return err
			}
			if err := a.oldSecrets(); err != nil {
				return err
			}
			_, err := a.nodeConfig()
			return err
		}
	}
	if _, code, done := a.parse(fl, args, 0); done {
		return nil, code, true
	}
	var err error
	fl.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "data", "tls-cert", "tls-key":
			err = errors.Join(err, f.Value.Set(a.absolute(f.Value.String())))
		case "path-extra":
			dirs := filepath.SplitList(f.Value.String())
			for i := range dirs {
				dirs[i] = a.absolute(dirs[i])
			}
			err = errors.Join(err, f.Value.Set(strings.Join(dirs, string(os.PathListSeparator))))
		}
		out = append(out, "--"+f.Name+"="+f.Value.String())
	})
	if err == nil {
		err = check()
	}
	if err != nil {
		return refuse(err)
	}
	return out, 0, false
}

// absolute leaves "" alone, which stands for no path.
func (a *App) absolute(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(a.Cwd, path)
}

// serviceEnv is what a job would inherit from the login shell, and STORMO_HOME:
// the jobs of the service get what those of an agent in a terminal get, and no
// other variable of the shell, which could hold a secret, ends up in the file.
func (a *App) serviceEnv(ctx context.Context, userHome string) map[string]string {
	var vars []string
	shell, err := service.LoginEnv(ctx, os.Getenv("SHELL"), shellLimit)
	if err != nil {
		vars = os.Environ()
		a.notice("cannot ask your login shell (%v): the service gets the PATH of the current environment, "+
			"and its other variables that jobs inherit", err)
	}
	for k, v := range shell {
		vars = append(vars, k+"="+v)
	}
	if android := os.Getenv("ANDROID_HOME"); android != "" {
		vars = append(vars, "ANDROID_HOME="+android)
	}
	env := map[string]string{}
	for _, v := range platform.JobEnv(vars) {
		name, value, _ := strings.Cut(v, "=")
		// These are of the session of now; launchd and systemd set their own.
		if name == "TMPDIR" || name == "XDG_RUNTIME_DIR" || strings.HasPrefix(name, "XDG_SESSION_") {
			continue
		}
		env[name] = value
	}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, "_proxy") && lower != "no_proxy" && strings.Contains(env[name], "@") {
			delete(env, name)
			a.notice("%s is not written in the service file: it holds a user or password, which a file must not keep", name)
		}
	}
	env["HOME"] = userHome
	if os.Getenv("STORMO_HOME") != "" {
		env["STORMO_HOME"] = a.Home
	}
	return env
}
