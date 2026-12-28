package cli

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// The fakes keep what is loaded in $FAKE/loaded and write every call to
// $FAKE/calls. With $FAKE/crash the program does not stay up.
var fakeTools = map[string]string{
	"launchctl": `echo "launchctl $*" >>"$FAKE/calls"
# With $FAKE/nogui nobody is logged in on the screen.
if [ -f "$FAKE/nogui" ]; then case $1 in enable|bootstrap|print) exit 125 ;; esac; fi
case $1 in
bootstrap) [ ! -f "$FAKE/loaded/$(basename "$3" .plist)" ] || exit 37
  touch "$FAKE/loaded/$(basename "$3" .plist)"; [ ! -f "$FAKE/crash" ] || cat "$FAKE/crash" >>"$FAKE_LOG" ;;
bootout) rm "$FAKE/loaded/${2##*/}" ;;
print) [ -f "$FAKE/loaded/${2##*/}" ] || exit 113
  if [ -f "$FAKE/crash" ]; then echo "	state = spawn scheduled"; else echo "	state = running"; fi ;;
esac
`,
	"systemctl": `echo "systemctl $*" >>"$FAKE/calls"
case $2 in
restart) touch "$FAKE/loaded/$3"; [ ! -f "$FAKE/crash" ] || cat "$FAKE/crash" >>"$FAKE_LOG" ;;
disable) rm -f "$FAKE/loaded/$4" ;;
is-active) [ -f "$FAKE/loaded/$3" ] && [ ! -f "$FAKE/crash" ] && echo active || { echo inactive; exit 3; } ;;
esac
`,
	"loginctl": `echo "loginctl $*" >>"$FAKE/calls"
echo no
`,
	"login-shell": `PATH=/from/login:/usr/bin:/bin; export PATH; export ANDROID_HOME=/sdk SECRET_TOKEN=hunter2; exec /bin/sh -c "$4"
`,
}

// newService is a local App whose service tools are fakes and whose HOME is
// temporary.
func newService(t *testing.T, goos string) (l *local, userHome, fake string) {
	t.Helper()
	l = newLocal(t)
	userHome, fake = fakeServices(t, l, goos)
	return l, userHome, fake
}

// fakeServices gives l those fakes.
func fakeServices(t *testing.T, l *local, goos string) (userHome, fake string) {
	t.Helper()
	userHome, fake = t.TempDir(), t.TempDir()
	for name, body := range fakeTools {
		write(t, filepath.Join(fake, name), "#!/bin/sh\n"+body, 0o700)
	}
	if err := os.Mkdir(filepath.Join(fake, "loaded"), 0o700); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(userHome, "bin dir", "stormo")
	write(t, program, "", 0o700)
	t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", userHome)
	t.Setenv("STORMO_HOME", "")
	t.Setenv("ANDROID_HOME", "")
	t.Setenv("SHELL", filepath.Join(fake, "login-shell"))
	t.Setenv("FAKE", fake)
	t.Setenv("FAKE_LOG", filepath.Join(l.app.Home, "logs", "agent.log"))
	oldOS, oldExe, oldTemp, oldSettle := serviceOS, serviceExecutable, serviceTemp, serviceSettle
	t.Cleanup(func() { serviceOS, serviceExecutable, serviceTemp, serviceSettle = oldOS, oldExe, oldTemp, oldSettle })
	serviceOS, serviceSettle = goos, 10*time.Millisecond
	serviceExecutable = func() (string, error) { return program, nil }
	serviceTemp = func() []string { return nil }
	write(t, filepath.Join(l.app.Home, "agent", "config.yaml"),
		"coordinator: https://127.0.0.1:1\nfingerprint: "+fingerprint+"\ntoken: node-token\n", 0o600)
	return userHome, fake
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func perm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Errorf("%s: mode %04o, want %04o", path, info.Mode().Perm(), want)
	}
}

func TestServiceInstallStatusUninstall(t *testing.T) {
	for goos, c := range map[string]struct{ file, start, stop string }{
		"darwin": {"Library/LaunchAgents/io.github.lorexoff.stormo.agent.plist", "launchctl bootstrap gui/", "launchctl bootout gui/"},
		"linux":  {".config/systemd/user/stormo-agent.service", "systemctl --user restart stormo-agent.service", "systemctl --user disable --now stormo-agent.service"},
	} {
		t.Run(goos, func(t *testing.T) {
			l, userHome, fake := newService(t, goos)
			file := filepath.Join(userHome, c.file)
			l.want(model.ExitOK, "service", "status")
			contains(t, l.out.String(), "server: not installed", "agent: not installed")

			l.want(model.ExitOK, "service", "install", "agent", "--", "--path-extra", "/extra/one")
			b := readFile(t, file)
			contains(t, b, "bin dir/stormo", "--path-extra=/extra/one", "/from/login:/usr/bin:/bin", userHome, "/sdk")
			if strings.Contains(b, "hunter2") || strings.Contains(b, "SECRET") || strings.Contains(b, "STORMO_HOME") {
				t.Errorf("more environment than asked:\n%s", b)
			}
			perm(t, file, 0o600)
			perm(t, filepath.Join(l.app.Home, "logs"), 0o700)
			perm(t, filepath.Join(l.app.Home, "logs", "agent.log"), 0o600)
			contains(t, readFile(t, filepath.Join(fake, "calls")), c.start)
			if goos == "linux" {
				contains(t, l.errs.String(), "loginctl enable-linger")
				if strings.Contains(readFile(t, filepath.Join(fake, "calls")), "enable-linger") {
					t.Error("linger was enabled")
				}
			}

			// A second installation replaces the first.
			t.Setenv("STORMO_HOME", l.app.Home)
			write(t, filepath.Join(fake, "calls"), "", 0o600)
			l.want(model.ExitOK, "service", "install", "agent", "--", "--path-extra", "/extra/two")
			b = readFile(t, file)
			contains(t, b, "--path-extra=/extra/two", "STORMO_HOME", l.app.Home)
			if strings.Contains(b, "/extra/one") {
				t.Errorf("old arguments left:\n%s", b)
			}
			calls := readFile(t, filepath.Join(fake, "calls"))
			contains(t, calls, c.start)
			if goos == "darwin" {
				contains(t, calls, c.stop) // without it the comparison below passes
			}
			if goos == "darwin" && strings.Index(calls, c.stop) > strings.Index(calls, c.start) {
				t.Errorf("not stopped before the start:\n%s", calls)
			}
			l.want(model.ExitOK, "service", "status")
			contains(t, l.out.String(), "server: not installed", "agent: running", file)

			l.want(model.ExitOK, "service", "uninstall", "agent")
			contains(t, readFile(t, filepath.Join(fake, "calls")), c.stop)
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Errorf("file left: %v", err)
			}
			l.want(model.ExitOK, "service", "uninstall", "agent")
			contains(t, l.errs.String(), "not installed")
		})
	}
}

func TestServiceThatDoesNotStayUp(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			l, _, fake := newService(t, goos)
			log := filepath.Join(l.app.Home, "logs", "agent.log")
			write(t, log, "older run\n", 0o644)
			write(t, filepath.Join(fake, "crash"), "stormo: no node token\n", 0o600)
			l.want(model.ExitInfra, "service", "install", "agent")
			contains(t, l.errs.String(), log, "stormo: no node token")
			// It stays installed, and the message says how to end that.
			contains(t, l.errs.String(), "tried again every 10 s", "stormo service uninstall agent")
			if strings.Contains(l.errs.String(), "older run") {
				t.Errorf("lines of an older run:\n%s", l.errs)
			}
			perm(t, log, 0o600)
			l.want(model.ExitOK, "service", "status")
			contains(t, l.out.String(), "agent: installed, not running")
			l.want(model.ExitOK, "service", "uninstall", "agent")
			contains(t, l.errs.String(), "removed")
		})
	}
}

func TestServiceWithoutALoginShell(t *testing.T) {
	l, userHome, fake := newService(t, "darwin")
	t.Setenv("SHELL", filepath.Join(fake, "missing"))
	t.Setenv("ANDROID_HOME", "/here/sdk")
	l.want(model.ExitOK, "service", "install", "server")
	contains(t, l.errs.String(), "PATH of the current environment")
	b := readFile(t, filepath.Join(userHome, "Library/LaunchAgents/io.github.lorexoff.stormo.server.plist"))
	contains(t, b, "<string>"+fake+":", "/here/sdk")
}

func TestServiceRefusals(t *testing.T) {
	l, userHome, fake := newService(t, "darwin")
	l.want(model.ExitOK, "service", "--help")
	contains(t, l.out.String(), "usage: stormo service", "example")
	l.want(model.ExitOK, "service", "install", "-h")
	for _, args := range [][]string{
		{"service"}, {"service", "install"}, {"service", "install", "nope"}, {"service", "nope", "agent"},
		{"service", "status", "agent"}, {"service", "install", "agent", "--max-jobs", "2"},
		{"service", "uninstall", "agent", "--", "x"},
		{"service", "restart"}, {"service", "restart", "nope"}, {"service", "restart", "agent", "--", "x"},
		{"service", "install", "agent", "--", "--join", "stormo://h:1/n?fp=a#s3cret"},
		{"service", "install", "agent", "--", "--join=s3cret"}, {"service", "install", "agent", "--", "--join", "-"},
		{"service", "install", "agent", "--", "stormo://h:1/n?fp=a#s3cret"},
		{"service", "install", "agent", "--", "--path-extra=stormo://h/#s3cret"},
		{"service", "install", "agent", "--", "--max-jobs=stormo://h/#s3cret"},
		{"service", "install", "agent", "--", "--max-jobs", "-1"},
		{"service", "install", "agent", "--", "--url", "h:1"},
		{"service", "install", "agent", "--", "--coordinator", "http://127.0.0.1:1"},
		{"service", "install", "server", "--", "--token-file", "/t"},
		{"service", "install", "server", "--", "--join", "-"},
		{"service", "install", "server", "--", "--listen", ":7711"},
		{"service", "install", "server", "--", "--url", "nowhere"},
		{"service", "install", "server", "--", "--tls-cert", "/c"},
		{"service", "install", "server", "--", "--tls-cert", "/missing", "--tls-key", "/missing"},
	} {
		l.want(model.ExitConfig, args...)
		if strings.Contains(l.errs.String(), "s3cret") {
			t.Errorf("secret repeated: %s", l.errs)
		}
	}
	l.want(model.ExitConfig, "service", "install", "agent", "--", "--join", "stormo://h:1/n?fp=a#s3cret")
	contains(t, l.errs.String(), "stormo agent --join -", "then install the service")
	node := filepath.Join(l.app.Home, "agent", "config.yaml")
	if err := os.Rename(node, node+".away"); err != nil {
		t.Fatal(err)
	}
	l.want(model.ExitConfig, "service", "install", "agent")
	contains(t, l.errs.String(), "not a node yet", "stormo agent --join -")
	if err := os.Rename(node+".away", node); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(l.app.Home, "agent", "secrets.env")
	write(t, old, "X=1\n", 0o600)
	l.want(model.ExitConfig, "service", "install", "agent")
	contains(t, l.errs.String(), old+" is not used any more")
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(userHome)
	if err != nil {
		t.Fatal(err)
	}
	serviceTemp = func() []string { return []string{resolved} }
	l.want(model.ExitConfig, "service", "install", "agent")
	contains(t, l.errs.String(), "temporary")
	serviceTemp, serviceOS = func() []string { return nil }, "plan9"
	l.want(model.ExitConfig, "service", "install", "agent")
	if _, err := os.Stat(filepath.Join(fake, "calls")); !os.IsNotExist(err) {
		t.Errorf("a service tool was called: %v", err)
	}
	if _, err := os.Stat(filepath.Join(userHome, "Library")); !os.IsNotExist(err) {
		t.Errorf("something was written: %v", err)
	}
}

// The service runs from another folder than the one it is installed from.
func TestServicePathsAreAbsolute(t *testing.T) {
	l, userHome, _ := newService(t, "darwin")
	pair := filepath.Join(l.app.Cwd, "tls")
	if err := os.Mkdir(pair, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := tlsid.LoadOrCreate(pair); err != nil {
		t.Fatal(err)
	}
	l.want(model.ExitOK, "service", "install", "server", "--", "--listen", ":7711", "-url", "build.example.com:7711",
		"--data", "d", "--tls-cert=tls/cert.pem", "--tls-key", "tls/key.pem")
	contains(t, readFile(t, filepath.Join(userHome, "Library/LaunchAgents/io.github.lorexoff.stormo.server.plist")),
		"--listen=:7711<", "--url=build.example.com:7711<", "--data="+l.app.Cwd+"/d<",
		"--tls-cert="+l.app.Cwd+"/tls/cert.pem<", "--tls-key="+l.app.Cwd+"/tls/key.pem<")
	l.want(model.ExitOK, "service", "install", "agent", "--", "--max-jobs", "2", "--path-extra", "/abs:rel/bin")
	contains(t, readFile(t, filepath.Join(userHome, "Library/LaunchAgents/io.github.lorexoff.stormo.agent.plist")),
		"--max-jobs=2<", "--path-extra=/abs:"+l.app.Cwd+"/rel/bin<")
}

// There is one service of a role for each user, whatever the STORMO_HOME.
func TestServiceOfAnotherHome(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			l, userHome, fake := newService(t, goos)
			first := l.app.Home
			t.Setenv("STORMO_HOME", first)
			l.want(model.ExitOK, "service", "install", "agent")
			file := filepath.Join(userHome, "Library/LaunchAgents/io.github.lorexoff.stormo.agent.plist")
			if goos == "linux" {
				file = filepath.Join(userHome, ".config/systemd/user/stormo-agent.service")
			}
			before := readFile(t, file)

			l.app.Home = filepath.Join(t.TempDir(), "other 100% & home")
			t.Setenv("STORMO_HOME", l.app.Home)
			write(t, filepath.Join(l.app.Home, "agent", "config.yaml"), readFile(t, filepath.Join(first, "agent", "config.yaml")), 0o600)
			write(t, filepath.Join(fake, "calls"), "", 0o600)
			l.want(model.ExitOK, "service", "status")
			contains(t, l.out.String(), "agent: running", "home: "+first+"\n", filepath.Join(first, "logs", "agent.log"))
			for _, args := range [][]string{{"service", "install", "agent"}, {"service", "uninstall", "agent"}, {"service", "restart", "agent"}} {
				l.want(model.ExitConfig, args...)
				contains(t, l.errs.String(), "STORMO_HOME="+first)
			}
			calls := readFile(t, filepath.Join(fake, "calls"))
			if readFile(t, file) != before || strings.Contains(calls, "bootout") || strings.Contains(calls, "disable") ||
				strings.Contains(calls, "restart") {
				t.Errorf("the service of the other home was touched:\n%s", calls)
			}
			// A home with what the formats escape is read back as it is.
			other := l.app.Home
			l.app.Home = first
			l.want(model.ExitOK, "service", "uninstall", "agent")
			l.app.Home = other
			l.want(model.ExitOK, "service", "install", "agent")
			l.want(model.ExitOK, "service", "status")
			contains(t, l.out.String(), "home: "+other+"\n")
			l.want(model.ExitOK, "service", "uninstall", "agent")
		})
	}
}

// launchd slows down what does not say it is interactive; the agent builds.
// Without a graphical session there is no domain to load a service in.
func TestServiceOnMacOS(t *testing.T) {
	l, userHome, fake := newService(t, "darwin")
	for role, want := range map[string]bool{"agent": true, "server": false} {
		l.want(model.ExitOK, "service", "install", role)
		b := readFile(t, filepath.Join(userHome, "Library/LaunchAgents/io.github.lorexoff.stormo."+role+".plist"))
		if got := strings.Contains(b, "<key>ProcessType</key>\n\t<string>Interactive</string>"); got != want {
			t.Errorf("%s interactive: %v\n%s", role, got, b)
		}
		l.want(model.ExitOK, "service", "uninstall", role)
	}
	write(t, filepath.Join(fake, "nogui"), "", 0o600)
	l.want(model.ExitInfra, "service", "install", "agent")
	contains(t, l.errs.String(), "log in on the screen of that Mac once")
}

// A job of the service gets what a job of an agent in a terminal gets.
func TestServiceEnvironmentIsThatOfAJob(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			l, userHome, fake := newService(t, goos)
			write(t, filepath.Join(fake, "login-shell"), `#!/bin/sh
PATH=/from/login:/usr/bin:/bin
export TMPDIR=/of/this/session XDG_RUNTIME_DIR=/run/of/now XDG_SESSION_ID=session-7 XDG_SESSION_TYPE=tty
export PATH JAVA_HOME=/jdk DOCKER_HOST=ssh://build@docker.example.com LANG=it_IT.UTF-8 LC_ALL=C XDG_CONFIG_HOME=/xdg
export HTTP_PROXY=http://me:hunter2@proxy.example.com:8080 https_proxy=someone@proxy.example.com:8080
export HTTPS_PROXY=http://proxy.example.com:8080 NO_PROXY=a.example.com,@b SECRET_TOKEN=hunter3 HOME=/not/this
exec /bin/sh -c "$4"
`, 0o700)
			l.want(model.ExitOK, "service", "install", "agent")
			file := filepath.Join(userHome, "Library/LaunchAgents/io.github.lorexoff.stormo.agent.plist")
			if goos == "linux" {
				file = filepath.Join(userHome, ".config/systemd/user/stormo-agent.service")
			}
			b := readFile(t, file)
			contains(t, b, "/jdk", "ssh://build@docker.example.com", "it_IT.UTF-8", "LC_ALL", "/xdg",
				"http://proxy.example.com:8080", "a.example.com,@b", userHome)
			for _, not := range []string{"/of/this/session", "/run/of/now", "XDG_SESSION", "hunter", "SECRET", "/not/this", "me:", "someone@"} {
				if strings.Contains(b, not) {
					t.Errorf("%q in the file:\n%s", not, b)
				}
			}
			contains(t, l.errs.String(), "HTTP_PROXY", "https_proxy", "user or password")
			if strings.Contains(l.errs.String(), "hunter2") {
				t.Errorf("the password is printed: %s", l.errs)
			}
		})
	}
}

// What a package manager keeps at a stable link survives an upgrade.
func TestServiceRunsThePathItWasInstalledFrom(t *testing.T) {
	l, userHome, _ := newService(t, "darwin")
	brew := t.TempDir()
	cellar := func(version string) string {
		return filepath.Join(brew, "Cellar", "stormo", version, "bin", "stormo")
	}
	link := filepath.Join(brew, "bin", "stormo")
	install := func(version string) {
		write(t, cellar(version), "", 0o700)
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(link)
		if err := os.Symlink(cellar(version), link); err != nil {
			t.Fatal(err)
		}
	}
	install("0.1.0")
	serviceExecutable = func() (string, error) { return link, nil }
	l.want(model.ExitOK, "service", "install", "agent")
	b := readFile(t, filepath.Join(userHome, "Library/LaunchAgents/io.github.lorexoff.stormo.agent.plist"))
	contains(t, b, "<string>"+link+"</string>")
	install("0.2.0")
	if err := os.RemoveAll(filepath.Join(brew, "Cellar", "stormo", "0.1.0")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(link); err != nil {
		t.Errorf("the service runs what is gone: %v", err)
	}
}

// os.Executable resolves the links on Linux; how the program was called does
// not.
func TestInvokedPathKeepsTheLink(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "stormo")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	old := os.Args[0]
	t.Cleanup(func() { os.Args[0] = old })
	os.Args[0] = link
	if got, err := invoked(); err != nil || got != link {
		t.Errorf("invoked() = %q, %v, want %q", got, err, link)
	}
	os.Args[0] = "/bin/sh" // not this program
	if got, err := invoked(); err != nil || got != exe {
		t.Errorf("invoked() = %q, %v, want %q", got, err, exe)
	}
}

// When the running agent is the service, "stop it" is not enough to know
// how; and a join that cannot reach the coordinator does not last for ever.
func TestJoinSaysHowToStopTheService(t *testing.T) {
	l, _, _ := newService(t, "darwin")
	spool := filepath.Join(l.app.Home, "agent", "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := platform.TryLock(filepath.Join(spool, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	access := tlsid.Access{Host: "127.0.0.1:1", Fingerprint: fingerprint, Node: "n1", Secret: "s3cret"}.String()
	l.want(model.ExitConfig, "agent", "--join", access)
	contains(t, l.errs.String(), "stop it first")
	if strings.Contains(l.errs.String(), "service") {
		t.Errorf("no service is installed: %s", l.errs)
	}
	l.want(model.ExitOK, "service", "install", "agent")
	l.want(model.ExitConfig, "agent", "--join", access)
	contains(t, l.errs.String(), "stormo service uninstall agent", "stormo agent --join -", "stormo service install agent")

	// The commands it names, in that state: the first one stops the service,
	// which is when the lock goes, and the join goes on to the coordinator.
	l.want(model.ExitOK, "service", "uninstall", "agent")
	unlock()
	stop := l.started("agent", "--join", access)
	eventually(t, "the attempt", func() bool { return strings.Contains(l.errs.String(), "trying again") })
	stop()
	contains(t, l.errs.String(), "the code lasts 15 minutes")
}

// Every option of the server and of the agent reaches the service with the value
// it was given. A new option needs a value here.
func TestServiceKeepsEveryOption(t *testing.T) {
	l := newLocal(t)
	given := map[string]string{
		"listen": ":7711", "data": "/srv/stormo", "url": "build.example.com:7711", "tls-cert": "/srv/c.pem", "tls-key": "/srv/k.pem",
		"keep-snapshots": "7d", "keep-files": "36h", "keep-history": "90d",
		"join": "-", "max-jobs": "2", "path-extra": "/opt/bin", "min-free-disk": "20", "max-load": "0.7", "min-free-memory": "25", "only": "ana,bob", "power": "require",
		"keep-folders": "45d",
	}
	server, _ := l.app.serverFlags("server")
	agent, _ := l.app.agentFlags("agent")
	for _, fl := range []*flag.FlagSet{server, agent} {
		fl.VisitAll(func(f *flag.Flag) {
			if err := f.Value.Set(given[f.Name]); err != nil {
				t.Errorf("--%s: %v", f.Name, err)
			}
			if got := f.Value.String(); got != given[f.Name] || got == "" {
				t.Errorf("--%s: given %q, the service gets %q", f.Name, given[f.Name], got)
			}
		})
	}
}

// The file holds the options of the service: a restart must not write it.
func TestServiceRestartKeepsTheFile(t *testing.T) {
	for goos, c := range map[string]struct{ file, start string }{
		"darwin": {"Library/LaunchAgents/io.github.lorexoff.stormo.server.plist", "launchctl bootstrap gui/"},
		"linux":  {".config/systemd/user/stormo-server.service", "systemctl --user restart stormo-server.service"},
	} {
		t.Run(goos, func(t *testing.T) {
			l, userHome, fake := newService(t, goos)
			t.Setenv("FAKE_LOG", filepath.Join(l.app.Home, "logs", "server.log"))
			file := filepath.Join(userHome, c.file)
			l.want(model.ExitConfig, "service", "restart", "server")
			contains(t, l.errs.String(), "not installed", "stormo service install server")
			if _, err := os.Stat(filepath.Join(fake, "calls")); !os.IsNotExist(err) {
				t.Errorf("a service tool was called: %v", err)
			}

			l.want(model.ExitOK, "service", "install", "server", "--", "--listen", ":7711", "--url", "build.example.com:7711")
			// Edited by hand, so that writing it again would show.
			before := readFile(t, file) + "\n"
			write(t, file, before, 0o600)
			write(t, filepath.Join(fake, "calls"), "", 0o600)
			l.want(model.ExitOK, "service", "restart", "server")
			contains(t, l.errs.String(), "is running")
			if got := readFile(t, file); got != before {
				t.Errorf("the file was written:\n%s", got)
			}
			calls := readFile(t, filepath.Join(fake, "calls"))
			contains(t, calls, c.start)
			if goos == "darwin" { // stopped, and gone, before the start
				contains(t, calls, "launchctl bootout gui/", "launchctl print gui/")
				if strings.Index(calls, "bootout") > strings.Index(calls, "bootstrap") {
					t.Errorf("not stopped before the start:\n%s", calls)
				}
			}

			log := filepath.Join(l.app.Home, "logs", "server.log")
			write(t, log, "older run\n", 0o600)
			write(t, filepath.Join(fake, "crash"), "stormo: address in use\n", 0o600)
			l.want(model.ExitInfra, "service", "restart", "server")
			contains(t, l.errs.String(), "does not stay up", "stormo service status", log, "stormo: address in use")
			// Uninstalling would lose the options.
			if strings.Contains(l.errs.String(), "older run") || strings.Contains(l.errs.String(), "uninstall") {
				t.Errorf("wrong advice or old lines:\n%s", l.errs)
			}
			if got := readFile(t, file); got != before {
				t.Errorf("the file was written:\n%s", got)
			}
		})
	}
}

func TestServiceRestartSaysWhichProgramStarts(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			l, userHome, fake := newService(t, goos)
			installed, _ := serviceExecutable()
			l.want(model.ExitOK, "service", "install", "agent")

			// A link to the same program is the same program.
			link := filepath.Join(t.TempDir(), "stormo")
			if err := os.Symlink(installed, link); err != nil {
				t.Fatal(err)
			}
			serviceExecutable = func() (string, error) { return link, nil }
			l.want(model.ExitOK, "service", "restart", "agent")
			if strings.Contains(l.errs.String(), installed) {
				t.Errorf("warned for the same program:\n%s", l.errs)
			}

			other := filepath.Join(userHome, "new", "stormo")
			write(t, other, "", 0o700)
			serviceExecutable = func() (string, error) { return other, nil }
			l.want(model.ExitOK, "service", "restart", "agent")
			contains(t, l.errs.String(), installed, other, "another version")

			// Stopping what runs when it cannot start again would leave nothing.
			if err := os.Remove(installed); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(fake, "calls"), "", 0o600)
			l.want(model.ExitConfig, "service", "restart", "agent")
			contains(t, l.errs.String(), installed, other, "is not there", "stormo service install agent")
			if calls := readFile(t, filepath.Join(fake, "calls")); calls != "" {
				t.Errorf("the service was touched:\n%s", calls)
			}
		})
	}
}
