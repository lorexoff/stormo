package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// doctor runs "stormo doctor --json" and returns the checks by id, after the
// rules that hold for every one.
func (l *local) doctor(code int) map[string][2]string {
	l.t.Helper()
	l.want(code, "doctor", "--json")
	var d diagnosis
	if err := json.Unmarshal([]byte(l.out.String()), &d); err != nil {
		l.t.Fatalf("%v: %s", err, l.out)
	}
	if d.ExitCode != code {
		l.t.Errorf("exit_code %d, want %d", d.ExitCode, code)
	}
	got := map[string][2]string{}
	for _, c := range d.Checks {
		if _, twice := got[c.ID]; twice {
			l.t.Errorf("%s twice", c.ID)
		}
		if (c.Status == "ok") != (c.Fix == "") || !slices.Contains([]string{"ok", "warn", "fail"}, c.Status) {
			l.t.Errorf("%s: status %q with fix %q", c.ID, c.Status, c.Fix)
		}
		realCommands(l.t, c.Detail+" "+c.Fix)
		got[c.ID] = [2]string{c.Status, c.Detail + " -> " + c.Fix}
	}
	return got
}

// status compares the status of a check and what its line says.
func status(t *testing.T, got map[string][2]string, id, want string, says ...string) {
	t.Helper()
	c, there := got[id]
	if !there || c[0] != want {
		t.Errorf("%s: %q, want %s (%v)", id, c, want, got)
		return
	}
	contains(t, c[1], says...)
}

var mentioned = regexp.MustCompile(`\bstormo ([a-z]+)(?: ([a-z]+))?`)

// realCommands fails on a "stormo ..." that is not a command.
func realCommands(t *testing.T, text string) {
	t.Helper()
	for _, m := range mentioned.FindAllStringSubmatch(text, -1) {
		if commands[m[1]].run == nil && commands[m[1]+" "+m[2]].run == nil {
			t.Errorf("%q is not a command of stormo", m[0])
		}
	}
}

// Every command the source can suggest exists, also those no test reaches.
func TestDoctorNamesRealCommands(t *testing.T) {
	b := read(t, "doctor.go")
	if len(mentioned.FindAllString(b, -1)) < 8 {
		t.Fatal("the commands are not found")
	}
	for _, line := range strings.Split(b, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "//") {
			realCommands(t, line)
		}
	}
}

// listing is every file below the folders, with what a change would show.
func listing(t *testing.T, dirs ...string) string {
	t.Helper()
	var b strings.Builder
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // a folder that is not there
			}
			info, err := d.Info()
			if err == nil {
				fmt.Fprintln(&b, path, info.Mode(), info.Size(), info.ModTime().UnixNano())
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

func TestDoctorOnAMachineWithNothing(t *testing.T) {
	l := newLocal(t)
	l.app.Home, l.app.Cwd = filepath.Join(t.TempDir(), "none"), t.TempDir()
	got := l.doctor(model.ExitConfig)
	status(t, got, "client.config", "fail", "stormo connect -")
	status(t, got, "project.file", "warn", "stormo init --write")
	status(t, got, "git", "ok")
	if _, err := os.Stat(l.app.Home); !os.IsNotExist(err) {
		t.Errorf("the home was created: %v", err)
	}
	for id := range got {
		if strings.HasPrefix(id, "node.") {
			t.Errorf("%s on a machine that is not a node", id)
		}
	}
	// As text: one line each, ending with what solves it.
	l.want(model.ExitConfig, "doctor")
	for line := range strings.Lines(l.out.String()) {
		if !regexp.MustCompile(`^(ok|warn|fail) +[a-z._]+: .+\n$`).MatchString(line) {
			t.Errorf("line %q", line)
		}
		if strings.HasPrefix(line, "fail") && !strings.HasSuffix(line, "stormo connect -\n") {
			t.Errorf("does not end with the command: %q", line)
		}
	}
	l.want(model.ExitOK, "doctor", "--help")
	contains(t, l.out.String(), "usage: stormo doctor")
	l.want(model.ExitOK, "help")
	contains(t, l.out.String(), "doctor")
}

func TestDoctorOfAClient(t *testing.T) {
	w := newWorld(t)
	before := listing(t, w.app.Home, w.app.Cwd)
	got := w.doctor(model.ExitOK)
	for _, id := range []string{"client.config", "client.coordinator", "client.fingerprint", "client.protocol", "client.clock", "client.access", "project.file", "git"} {
		status(t, got, id, "ok")
	}
	if after := listing(t, w.app.Home, w.app.Cwd); after != before {
		t.Errorf("something changed:\n%s\n%s", before, after)
	}

	answer := func(change func(http.ResponseWriter)) {
		w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
			change(rw)
			real.ServeHTTP(rw, r)
		})
	}
	answer(func(rw http.ResponseWriter) {
		rw.Header().Set("Date", time.Now().Add(-5*time.Minute).UTC().Format(http.TimeFormat))
	})
	status(t, w.doctor(model.ExitOK), "client.clock", "warn", "5m")
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set("Stormo-Protocol", "2")
		rw.WriteHeader(http.StatusUpgradeRequired)
	})
	status(t, w.doctor(model.ExitConfig), "client.protocol", "fail", "stormo version")
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) { rw.WriteHeader(http.StatusOK) })
	status(t, w.doctor(model.ExitConfig), "client.coordinator", "fail", "stormo connect --replace -")
	w.setIntercept(nil)

	config := filepath.Join(w.app.Home, "config.yaml")
	good := read(t, config)
	write(t, config, strings.Replace(good, "api-token", "wrong-S3CRET", 1), 0o600)
	got = w.doctor(model.ExitConfig)
	status(t, got, "client.access", "fail", "stormo connect --replace -")
	status(t, got, "client.coordinator", "ok")
	write(t, config, strings.Replace(good, fingerprint, "sha256:"+strings.Repeat("ab", 32), 1), 0o600)
	status(t, w.doctor(model.ExitConfig), "client.fingerprint", "fail", "stormo connect --replace -")
	write(t, config, "coordinator: https://127.0.0.1:1\nfingerprint: "+fingerprint+"\ntoken: wrong-S3CRET\n", 0o600)
	status(t, w.doctor(model.ExitConfig), "client.coordinator", "fail", "stormo service status")
	write(t, config, good, 0o644)
	status(t, w.doctor(model.ExitConfig), "client.config", "fail", "chmod 600 "+config)
	// Nothing that is pasted in a report holds a token or a password.
	for _, bad := range []string{
		"coordinator: https://me:S3CRET@127.0.0.1:1\ntoken: t\n",
		"stormo://127.0.0.1:1?fp=x#S3CRET\n",
		"coordinator: https://127.0.0.1:1\ntoken: t\nstormo://h/n#S3CRET: 1\n",
		"token: [S3CRET]\n",
	} {
		write(t, config, bad, 0o600)
		w.want(model.ExitConfig, "doctor")
		if strings.Contains(w.out.String()+w.errs.String(), "S3CRET") {
			t.Errorf("%q: the secret is shown:\n%s", bad, w.out)
		}
	}
}

// Every check has a limit, and one that hangs does not stop the others.
func TestDoctorLimitsEveryCheck(t *testing.T) {
	old := doctorLimit
	t.Cleanup(func() { doctorLimit = old })
	doctorLimit = time.Second
	w := newWorld(t)
	w.setIntercept(func(_ http.ResponseWriter, r *http.Request, _ http.Handler) { <-r.Context().Done() })
	write(t, filepath.Join(w.app.Home, "agent", "config.yaml"), "coordinator: "+w.url+"\nfingerprint: "+fingerprint+"\ntoken: node-token\n", 0o600)
	_, fake := fakeServices(t, w.local, "linux")
	// git has to answer within the limit: the real one may not, on a loaded machine.
	write(t, filepath.Join(fake, "git"), "#!/bin/sh\nexit 0\n", 0o700)
	write(t, filepath.Join(w.app.Home, "agent", "config.yaml"), "coordinator: "+w.url+"\nfingerprint: "+fingerprint+"\ntoken: node-token\n", 0o600)
	w.app.detect = func(ctx context.Context) model.NodeInfo { <-ctx.Done(); return model.NodeInfo{} }
	start := time.Now()
	got := w.doctor(model.ExitConfig)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
	status(t, got, "client.coordinator", "fail")
	status(t, got, "node.coordinator", "fail")
	status(t, got, "node.tools", "warn", "in time")
	status(t, got, "git", "ok")
}

func TestDoctorOfANode(t *testing.T) {
	w := newWorld(t)
	userHome, fake := fakeServices(t, w.local, "darwin")
	token := w.enroll("n1")
	agentConfig := filepath.Join(w.app.Home, "agent", "config.yaml")
	write(t, agentConfig, "coordinator: "+w.url+"\nfingerprint: "+fingerprint+"\ntoken: "+token+"\n", 0o600)
	if err := os.Remove(filepath.Join(w.app.Home, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(w.app.Cwd, "stormo.yaml"), "project: example\njobs:\n  test:\n    run: echo\n    secrets: [API_KEY, DB_URL]\n", 0o644)
	secrets := filepath.Join(w.app.Home, "secrets", "example.env")
	write(t, secrets, "API_KEY=S3CRET-value\n", 0o600)
	write(t, filepath.Join(fake, "docker"), "#!/bin/sh\necho v2\n", 0o700)
	info := nodeInfo(context.Background())
	info.DiskFree = 200 << 30
	w.app.detect = func(context.Context) model.NodeInfo { return info }

	before := listing(t, w.app.Home, w.app.Cwd, userHome)
	got := w.doctor(model.ExitOK)
	for _, id := range []string{"node.config", "node.coordinator", "node.fingerprint", "node.protocol", "node.clock", "node.registration",
		"node.docker", "node.compose", "node.disk", "node.power", "node.sleep"} {
		status(t, got, id, "ok")
	}
	status(t, got, "node.tools", "ok", "docker 29.0")
	status(t, got, "node.service", "warn", "stormo service install agent")
	status(t, got, "node.secrets", "warn", "DB_URL", secrets)
	if strings.Contains(w.out.String(), "S3CRET") || strings.Contains(w.out.String(), token) {
		t.Errorf("a secret is shown:\n%s", w.out)
	}
	if strings.Contains(w.out.String(), "client.") {
		t.Errorf("not a client:\n%s", w.out)
	}
	if after := listing(t, w.app.Home, w.app.Cwd, userHome); after != before {
		t.Errorf("something changed:\n%s\n%s", before, after)
	}

	info.Tools, info.DockerRunning, info.OnAC, info.DiskFree = map[string]string{"go": "1.27"}, false, false, 3<<30
	info.PowerIssues = []string{"sleeps by itself on mains power after 1 min", "closing the lid puts the node to sleep", "running on battery"}
	got = w.doctor(model.ExitConfig)
	status(t, got, "node.docker", "warn", "not installed, or does not run")
	status(t, got, "node.disk", "fail", "3.0 GiB")
	status(t, got, "node.power", "warn", "battery")
	status(t, got, "node.sleep", "warn", "sleeps by itself on mains power after 1 min; ", "keep it open while it works", " -> sudo pmset -c sleep 0")
	if line := got["node.sleep"][1]; !strings.HasSuffix(line, "sudo pmset -c sleep 0") {
		t.Errorf("more than the one setting: %q", line)
	}
	// Agents run the suggested commands as they are: a closed lid is only said,
	// and what does not stop a job is left alone.
	info.PowerIssues = []string{"disksleep is 10 on AC, expected 0", "standby is 1 on AC, expected 0",
		"powernap is 1 on AC, expected 0", "closing the lid puts the node to sleep"}
	got = w.doctor(model.ExitConfig)
	status(t, got, "node.sleep", "ok", "closing the lid puts this node to sleep: keep it open while it works")
	for _, c := range got {
		if strings.Contains(c[1], "disablesleep") || strings.Contains(c[1], "disksleep 0") {
			t.Errorf("suggested: %q", c[1])
		}
	}
	if _, there := got["node.compose"]; there {
		t.Error("compose without docker")
	}
	info.Tools, info.DiskFree = map[string]string{"docker": model.Unknown}, 200<<30
	write(t, filepath.Join(fake, "docker"), "#!/bin/sh\nexit 1\n", 0o700)
	got = w.doctor(model.ExitOK)
	status(t, got, "node.tools", "warn", "docker")
	status(t, got, "node.docker", "warn", "docker version")
	status(t, got, "node.compose", "warn", "docker compose version")

	// The service, as installed, then down.
	w.want(model.ExitOK, "service", "install", "agent")
	status(t, w.doctor(model.ExitOK), "node.service", "ok")
	write(t, filepath.Join(fake, "crash"), "", 0o600)
	status(t, w.doctor(model.ExitConfig), "node.service", "fail", "stormo service install agent")
	if err := os.Remove(filepath.Join(fake, "crash")); err != nil {
		t.Fatal(err)
	}

	if err := w.core.RemoveNode(context.Background(), "n1"); err != nil {
		t.Fatal(err)
	}
	got = w.doctor(model.ExitConfig)
	status(t, got, "node.registration", "fail", "stormo node enroll", "stormo service uninstall agent", "stormo agent --join -")
	// Without the service, the node would work only while that terminal is open.
	if line := got["node.registration"][1]; !strings.HasSuffix(line, "stormo service install agent") {
		t.Errorf("the service is not installed again: %q", line)
	}
}

// A path in a command is run as it is written.
func TestDoctorQuotesPaths(t *testing.T) {
	l := newLocal(t)
	l.app.Home = filepath.Join(t.TempDir(), "a $HOME's")
	write(t, filepath.Join(l.app.Home, "config.yaml"), "token: t\n", 0o644)
	got := l.doctor(model.ExitConfig)
	status(t, got, "client.config", "fail", `chmod 600 '`+strings.ReplaceAll(l.app.Home, "'", `'\''`)+`/config.yaml'`)
}

// What doctor shows is pasted in public, and a value can be written by mistake
// anywhere in stormo.yaml: nothing of a file that is not valid is quoted.
func TestDoctorQuotesNothingOfAnInvalidProjectFile(t *testing.T) {
	w := newWorld(t)
	fakeServices(t, w.local, "linux")
	write(t, filepath.Join(w.app.Home, "agent", "config.yaml"),
		"coordinator: "+w.url+"\nfingerprint: "+fingerprint+"\ntoken: "+w.enroll("n1")+"\n", 0o600)
	const job = "project: example\njobs:\n  test:\n    run: echo\n"
	for _, file := range []string{
		job + "    secrets: [API_KEY=S3CRET]\n",
		job + "    setup: { run: echo, secrets: [API_KEY=S3CRET] }\n",
		"setup: { run: echo, secrets: [API_KEY=S3CRET] }\n" + job,
		job + "    secrets: S3CRET\n",
		job + "    S3CRET: 1\n",
		"project: S3CRET=x\njobs:\n  test:\n    run: echo\n",
		job + "  S3CRET=x:\n    run: echo\n",
		job + "cache_dirs: [../S3CRET]\n",
	} {
		write(t, filepath.Join(w.app.Cwd, "stormo.yaml"), file, 0o644)
		for _, args := range [][]string{{"doctor"}, {"doctor", "--json"}} {
			w.want(model.ExitConfig, args...)
			if shown := w.out.String() + w.errs.String(); strings.Contains(shown, "S3CRET") {
				t.Errorf("%q: %v shows it:\n%s", file, args, shown)
			}
		}
		got := w.doctor(model.ExitConfig)
		status(t, got, "project.file", "fail", "stormo validate")
		if _, there := got["node.secrets"]; there {
			t.Errorf("%q: node.secrets of a file that is not valid", file)
		}
	}
}

// The node checks use the limits the agent of this machine was started with.
func TestDoctorUsesTheLimitsOfTheNode(t *testing.T) {
	w := newWorld(t)
	fakeServices(t, w.local, "darwin")
	token := w.enroll("n1")
	write(t, filepath.Join(w.app.Home, "agent", "config.yaml"), "coordinator: "+w.url+"\nfingerprint: "+fingerprint+"\ntoken: "+token+"\n", 0o600)
	info := nodeInfo(context.Background())
	info.DiskFree, info.OnAC = 3<<30, false
	w.app.detect = func(context.Context) model.NodeInfo { return info }
	saved := filepath.Join(w.app.Home, "agent", "spool", "node.json")

	write(t, saved, `{"os":["macos"],"limits":{"min_disk_free":1073741824,"power":"ignore"}}`, 0o600)
	got := w.doctor(model.ExitOK)
	status(t, got, "node.disk", "ok", "3.0 GiB")
	status(t, got, "node.power", "ok", "battery")

	write(t, saved, `{"os":["macos"],"limits":{"min_disk_free":5368709120,"power":"require"}}`, 0o600)
	got = w.doctor(model.ExitConfig)
	status(t, got, "node.disk", "fail", "3.0 GiB", "less than 5.0 GiB")
	status(t, got, "node.power", "fail", "battery", "no job")
}

// The string in the file "access" makes an administrator of whoever
// uses it. Nobody is sent to it, unless this machine is the coordinator.
func TestNobodyIsSentToTheAdminsString(t *testing.T) {
	const ask, file = "stormo token create <name> --role user", "\"access\""
	w := newWorld(t)
	eve := w.as("eve", "viewer")
	eve.want(model.ExitOK, "doctor")
	w.want(model.ExitOK, "token", "revoke", "eve")
	got := eve.doctor(model.ExitConfig)
	status(t, got, "client.access", "fail", "revoked", "ask an administrator", ask, "stormo connect --replace -")

	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, "1")
		rw.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(rw).Encode(api.Error{Error: "this access has expired\x1b[2J: stormo://h/#S3CRET", ExitCode: model.ExitConfig})
	})
	got = eve.doctor(model.ExitConfig)
	status(t, got, "client.access", "fail", "has expired")
	if line := got["client.access"][1]; strings.ContainsAny(line, "\x1b") || strings.Contains(line, "S3CRET") {
		t.Errorf("%q", line)
	}

	l := newLocal(t)
	texts := func() []string {
		l.want(model.ExitConfig, "status")
		return []string{l.errs.String(), l.doctor(model.ExitConfig)["client.config"][1]}
	}
	for _, text := range texts() {
		contains(t, text, "ask an administrator", ask, "stormo connect -")
		if strings.Contains(text, file) || strings.Contains(text, "server/access") {
			t.Errorf("names the file: %s", text)
		}
	}
	l.want(model.ExitOK, "connect", "--help")
	contains(t, l.out.String(), ask, "administrator")
}

// Who runs only the coordinator here has nothing to repair, and is
// told how to use it.
func TestDoctorOfACoordinator(t *testing.T) {
	s := newLocal(t)
	stop := s.started("server", "--listen", "127.0.0.1:0")
	s.listening(filepath.Join(s.app.Home, "server"))
	contains(t, s.errs.String(), "stormo token create <name> --role user") // for the others
	stop()
	got := s.doctor(model.ExitOK)
	access := filepath.Join(s.app.Home, "server", "access")
	status(t, got, "client.config", "ok", "runs the coordinator", "stormo connect - < "+access)
	s.want(model.ExitConfig, "status")
	contains(t, s.errs.String(), "stormo connect - < "+access)
}

func TestHomeFolderIsReplacedWhereAPathStarts(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, home); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for text, want := range map[string]string{
		home + "/a is not " + real + "/a": "~/a is not ~/a",
		home + " " + home + ":" + home:    "~ ~:~",
		"in '" + real + "/a b'":           "in ~/'a b'",
		"x=" + home + "/a, " + real:       "x=~/a, ~",
		"/private" + home + "/a":          "/private" + home + "/a",
		home + "er/a":                     home + "er/a",
	} {
		if got := withoutHome(text); got != want {
			t.Errorf("%s: got %s, want %s", text, got, want)
		}
	}
}

// The output is made to be pasted, and the home folder has the name
// of the user in it.
func TestDoctorHidesTheHomeFolder(t *testing.T) {
	for _, name := range []string{"ann", "ann b"} {
		l := newLocal(t)
		user := filepath.Join(t.TempDir(), name)
		t.Setenv("HOME", user)
		project := filepath.Join(user, "work", "app")
		if err := os.MkdirAll(filepath.Dir(project), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(l.app.Cwd, project); err != nil {
			t.Fatal(err)
		}
		l.app.Home, l.app.Cwd = filepath.Join(user, ".stormo"), project
		write(t, filepath.Join(l.app.Home, "config.yaml"), "token: t\n", 0o644)
		if err := os.RemoveAll(filepath.Join(project, ".git")); err != nil {
			t.Fatal(err)
		}
		got := l.doctor(model.ExitConfig)
		if strings.Contains(l.out.String(), user) {
			t.Errorf("the home is shown: %s", l.out)
		}
		status(t, got, "project.file", "ok", "~/work/app/stormo.yaml")
		// Still commands that run as they are.
		for id, path := range map[string]string{"client.config": filepath.Join(l.app.Home, "config.yaml"), "git": project} {
			_, fix, _ := strings.Cut(got[id][1], " -> ")
			args := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(fix, "chmod 600 "), "git -C "), " init")
			out, err := exec.Command("sh", "-c", "printf %s "+args).Output()
			if err != nil || string(out) != path {
				t.Errorf("%s: %q means %q, want %q (%v)", id, fix, out, path, err)
			}
		}
	}
	l := newLocal(t)
	l.want(model.ExitOK, "doctor", "--help")
	contains(t, l.out.String(), "address of the coordinator", "names")
}

func TestDoctorSaysWhatTheFoldersTake(t *testing.T) {
	l := newLocal(t)
	check := func(a *App) string {
		d := &diagnosis{}
		a.checkFolders(t.Context(), d)
		if len(d.Checks) != 1 || d.Checks[0].ID != "node.folders" || d.Checks[0].Status != checkOK {
			t.Fatalf("%+v", d.Checks)
		}
		return d.Checks[0].Detail
	}
	contains(t, check(l.app), "no folders of projects yet")
	for folder, size := range map[string]int{"web/lane-0": 1, "web@ana/lane-0": 1 << 20, "api/lane-0": 1} {
		base := filepath.Join(l.app.Home, "agent", "work", folder)
		for name, n := range map[string]int{"meta/state.json": 1, "src/f": size} {
			file := filepath.Join(base, name)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, make([]byte, n), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	contains(t, check(l.app), "3 folders of 2 projects take about 0.0 GiB, the largest web@ana/lane-0",
		"stormo agent --keep-folders says when unused ones are emptied")
	old := doctorLimit
	defer func() { doctorLimit = old }()
	doctorLimit = time.Nanosecond
	contains(t, check(l.app), "take more than")
}

// A local run empties the folders of projects that no job used for 30 days.
func TestLocalRunEmptiesOldFolders(t *testing.T) {
	l := newLocal(t)
	base := filepath.Join(l.app.localWork(), "old", "lane-0")
	for _, name := range []string{"meta/state.json", "meta/lock", "src/f"} {
		file := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	then := time.Now().Add(-31 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(base, "meta"), then, then); err != nil {
		t.Fatal(err)
	}
	l.want(model.ExitOK, "run", "sign")
	if _, err := os.Stat(filepath.Join(base, "src", "f")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("still there: %v", err)
	}
}
