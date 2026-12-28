package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain puts launchctl, systemctl and loginctl that only fail first in PATH:
// no test may reach the services of this machine.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "stormo-service-test-")
	if err != nil {
		panic(err)
	}
	for _, name := range []string{"launchctl", "systemctl", "loginctl"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			panic(err)
		}
	}
	_ = os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	_ = os.Setenv("HOME", dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

const hard = `/opt/a b/"q"'s &<x> 100% $HOME \n;`

func spec() Spec {
	return Spec{
		Role: "agent", Program: "/opt/a b/&<100%>$x/stormo",
		Args: []string{"--path-extra", hard, ";", ""},
		Env:  map[string]string{"PATH": hard, "HOME": "/home/u"},
		Log:  "/home/u/.stormo/logs/agent 100% &.log",
	}
}

func TestLaunchdFileIsEscaped(t *testing.T) {
	m := Manager{OS: "darwin", UserHome: "/Users/u", UID: 501}
	b, err := m.File(spec())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := m.Path("agent"), "/Users/u/Library/LaunchAgents/io.github.lorexoff.stormo.agent.plist"; got != want {
		t.Errorf("path %s, want %s", got, want)
	}
	for _, want := range []string{
		"<string>io.github.lorexoff.stormo.agent</string>", "&amp;&lt;100%&gt;$x/stormo</string>",
		"<key>ExitTimeOut</key>\n\t<integer>90</integer>", "<key>SuccessfulExit</key>\n\t\t<false/>",
		"<key>ThrottleInterval</key>",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %q in\n%s", want, b)
		}
	}
	if runtime.GOOS != "darwin" {
		return
	}
	path := filepath.Join(t.TempDir(), "a.plist")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("plutil", "-lint", path).CombinedOutput(); err != nil {
		t.Fatalf("plutil: %s", out)
	}
	// What launchd reads back is exactly what was asked for.
	for key, want := range map[string]string{
		"ProgramArguments.0": spec().Program, "ProgramArguments.3": hard, "ProgramArguments.4": ";",
		"EnvironmentVariables.PATH": hard, "StandardErrorPath": spec().Log,
	} {
		out, err := exec.Command("plutil", "-extract", key, "raw", "-o", "-", path).Output()
		if err != nil || strings.TrimSuffix(string(out), "\n") != want {
			t.Errorf("%s = %q (%v), want %q", key, out, err, want)
		}
	}
}

func TestSystemdFileIsEscaped(t *testing.T) {
	m := Manager{OS: "linux", UserHome: "/home/u"}
	b, err := m.File(spec())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := m.Path("agent"), "/home/u/.config/systemd/user/stormo-agent.service"; got != want {
		t.Errorf("path %s, want %s", got, want)
	}
	quoted := `"/opt/a b/\"q\"'s &<x> 100%% $HOME \\n;"`
	for _, want := range []string{
		"\nExecStart=:\"/opt/a b/&<100%%>$x/stormo\" \"agent\" \"--path-extra\" " + quoted + ` ";" ""` + "\n",
		"\nEnvironment=\"HOME=/home/u\"\n",
		"\nEnvironment=\"PATH=" + quoted[1:] + "\n",
		"\nStandardOutput=append:/home/u/.stormo/logs/agent 100%% &.log\n",
		"\nStandardError=append:/home/u/.stormo/logs/agent 100%% &.log\n",
		"\nRestart=on-failure\n", "\nRestartSec=10\n", "\nTimeoutStopSec=90\n", "\nKillMode=mixed\n",
		"\nStartLimitIntervalSec=0\n", "\nWantedBy=default.target\n",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %q in\n%s", want, b)
		}
	}
}

// What the file says is read back as it was, with all that the formats escape.
func TestRunsAndLogAreReadBack(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		m := Manager{OS: goos, UserHome: t.TempDir()}
		s := spec()
		b, err := m.File(s)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(m.Path("agent")), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.Path("agent"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := m.Runs("agent"); got != s.Program {
			t.Errorf("%s: runs %q, want %q", goos, got, s.Program)
		}
		if got := m.Log("agent"); got != s.Log {
			t.Errorf("%s: log %q, want %q", goos, got, s.Log)
		}
		if got, ok := m.Args("agent"); !ok || !slices.Equal(got, s.Args) {
			t.Errorf("%s: arguments %q, want %q", goos, got, s.Args)
		}
		if goos == "linux" { // changed by hand, it still says the program
			b = []byte(strings.Replace(string(b), ` ";"`, " ;", 1))
			if err := os.WriteFile(m.Path("agent"), b, 0o600); err != nil {
				t.Fatal(err)
			}
			if got, ok := m.Args("agent"); ok || m.Runs("agent") != s.Program {
				t.Errorf("arguments %q, program %q", got, m.Runs("agent"))
			}
		}
	}
}

func TestFileRefusesWhatCannotBeWritten(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		for _, bad := range []string{"a\nExecStartPre=/bin/x", "a\x00", "a\xff"} {
			for _, change := range []func(*Spec){
				func(s *Spec) { s.Args = []string{bad} },
				func(s *Spec) { s.Env["PATH"] = bad },
				func(s *Spec) { s.Program = "/opt/" + bad },
				func(s *Spec) { s.Log = "/opt/" + bad },
			} {
				s := spec()
				change(&s)
				if _, err := (Manager{OS: goos, UserHome: "/h"}).File(s); err == nil {
					t.Errorf("%s: %q accepted", goos, bad)
				}
			}
		}
	}
	// systemd takes no quote or backslash in the program path.
	for _, bad := range []string{`/a"b`, `/a'b`, `/a\b`} {
		s := spec()
		s.Program = bad
		if _, err := (Manager{OS: "linux", UserHome: "/h"}).File(s); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestProgram(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "bin", "stormo")
	built := filepath.Join(dir, "go-build123", "exe", "stormo")
	for _, p := range []string{real, built} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	// The link is what stays after an upgrade.
	if got, err := Program(link, nil); err != nil || got != link {
		t.Errorf("Program(link) = %q, %v", got, err)
	}
	if _, err := Program(built, nil); err == nil {
		t.Error("go run build accepted")
	}
	if _, err := Program(link, []string{dir}); err == nil {
		t.Error("temporary folder accepted")
	}
	if _, err := Program(real, TempDirs()); err == nil {
		t.Error("the system temporary folder accepted")
	}
}

func TestLoginEnv(t *testing.T) {
	shell := func(body string) string {
		p := filepath.Join(t.TempDir(), "sh")
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ctx := context.Background()
	// Noise of the rc files before the marker is not taken for the answer.
	env, err := LoginEnv(ctx, shell("echo PATH=/noise\n[ \"$1$2$3\" = -i-l-c ] || exit 1\nPATH=/from/shell:/usr/bin:/bin; export PATH\nexec /bin/sh -c \"$4\"\n"), 5*time.Second)
	if err != nil || env["PATH"] != "/from/shell:/usr/bin:/bin" {
		t.Errorf("PATH %q, %v", env["PATH"], err)
	}
	for _, bad := range []string{"", "/does/not/exist", shell("exit 1"), shell("echo hello")} {
		if _, err := LoginEnv(ctx, bad, 5*time.Second); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	start := time.Now()
	if _, err := LoginEnv(ctx, shell("sleep 30 & sleep 30"), 200*time.Millisecond); err == nil {
		t.Error("a stuck shell answered")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("waited %s", d)
	}
}
