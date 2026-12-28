// Package service makes the Stormo coordinator and agent start by themselves:
// a LaunchAgent on macOS, a systemd user unit on Linux. Never as root.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lorexoff/stormo/internal/archive"

	"github.com/lorexoff/stormo/internal/nowait"
)

// Roles are the programs that can be a service.
var Roles = []string{"server", "agent"}

const (
	// stopSeconds is what the agent gets to hand in its results.
	stopSeconds = 90
	// waitSeconds is the pause before a failed program is started again.
	waitSeconds = 10
	// toolLimit bounds launchctl and systemctl, which wait for a program to stop.
	toolLimit = 2 * time.Minute
)

// Spec is what a service runs.
type Spec struct {
	Role    string
	Program string // absolute, as it was called: links are kept
	Args    []string
	Env     map[string]string
	Log     string // standard output and error
}

// Manager writes and loads the services of one user.
type Manager struct {
	OS       string // as in runtime.GOOS: darwin or linux
	UserHome string
	UID      int
	Settle   time.Duration // how long a started program must stay up
}

// Name is the label of launchd, or the unit of systemd.
func (m Manager) Name(role string) string {
	if m.OS == "darwin" {
		return "io.github.lorexoff.stormo." + role
	}
	return "stormo-" + role + ".service"
}

// Path is the file that defines the service.
func (m Manager) Path(role string) string {
	if m.OS == "darwin" {
		return filepath.Join(m.UserHome, "Library", "LaunchAgents", m.Name(role)+".plist")
	}
	return filepath.Join(m.UserHome, ".config", "systemd", "user", m.Name(role))
}

// File is the content of Path. A control character cannot be written in either
// format, and in a unit file a new line would add a directive.
func (m Manager) File(s Spec) ([]byte, error) {
	values := append([]string{s.Program, s.Log, m.UserHome}, s.Args...)
	for k, v := range s.Env {
		values = append(values, k, v)
	}
	for _, v := range values {
		if !utf8.ValidString(v) || strings.ContainsFunc(v, unicode.IsControl) {
			return nil, fmt.Errorf("%q cannot be written in a service file", v)
		}
	}
	if m.OS == "darwin" {
		return m.plist(s), nil
	}
	return unit(s)
}

// Install writes the service, replacing the one of the same role, starts it and
// checks that it is still up after Settle.
func (m Manager) Install(ctx context.Context, s Spec) error {
	content, err := m.File(s)
	if err != nil {
		return err
	}
	since, err := prepareLog(s.Log)
	if err != nil {
		return err
	}
	path := m.Path(s.Role)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	err = archive.WriteAtomic(path, 0o600, func(w io.Writer) error {
		_, err := w.Write(content)
		return err
	})
	if err != nil {
		return err
	}
	return m.start(ctx, s.Role, s.Log, since,
		fmt.Sprintf("\"stormo service uninstall %s\" removes it", s.Role))
}

// Restart stops the installed service and starts it again: its file, which holds
// its options, is not written. log is where it writes.
func (m Manager) Restart(ctx context.Context, role, log string) error {
	since, err := prepareLog(log)
	if err != nil {
		return err
	}
	return m.start(ctx, role, log, since, "\"stormo service status\" tells its state")
}

// Stop ends what runs of the service, and waits for it to be over. The service
// stays installed: Restart starts it again.
func (m Manager) Stop(ctx context.Context, role string) error {
	if m.OS == "darwin" {
		return m.bootout(ctx, role)
	}
	_, err := run(ctx, "systemctl", "--user", "stop", m.Name(role))
	return err
}

// start stops what runs of the service, waiting for it to be over, starts it and
// checks that it is still up after Settle. If not, advice says what to do.
func (m Manager) start(ctx context.Context, role, log string, since int64, advice string) error {
	var err error
	if m.OS == "darwin" {
		err = m.bootstrap(ctx, role)
	} else {
		err = m.restart(ctx, role)
	}
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(m.Settle):
	}
	if !m.Running(ctx, role) {
		return fmt.Errorf("%s does not stay up. It stays installed and is tried again every %d s; "+
			"%s. Its log is %s%s", m.Name(role), waitSeconds, advice, log, LastLines(log, since))
	}
	return nil
}

// Uninstall stops and removes the service. found is false if there was none.
func (m Manager) Uninstall(ctx context.Context, role string) (found bool, err error) {
	path := m.Path(role)
	_, err = os.Lstat(path)
	found = err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	switch {
	case m.OS == "darwin":
		// Also without the file: it can still be loaded.
		err = m.bootout(ctx, role)
	case found:
		_, err = run(ctx, "systemctl", "--user", "disable", "--now", m.Name(role))
	default:
		return false, nil
	}
	if err != nil || !found {
		return found, err
	}
	if err := os.Remove(path); err != nil {
		return true, err
	}
	if m.OS != "darwin" {
		_, err = run(ctx, "systemctl", "--user", "daemon-reload")
	}
	return true, err
}

// Installed says whether the service file is there.
func (m Manager) Installed(role string) bool {
	_, err := os.Lstat(m.Path(role))
	return err == nil
}

// Running says whether the program of the service is up now.
func (m Manager) Running(ctx context.Context, role string) bool { return m.Check(ctx, role) == nil }

// Check is nil if Running, else what launchctl or systemctl says: that the service
// does not run, or why it cannot tell.
func (m Manager) Check(ctx context.Context, role string) error {
	if m.OS != "darwin" {
		_, err := run(ctx, "systemctl", "--user", "is-active", m.Name(role))
		return err
	}
	out, err := run(ctx, "launchctl", "print", m.target(role))
	if err != nil {
		return err
	}
	for line := range strings.Lines(out) {
		if strings.TrimSpace(line) == "state = running" {
			return nil
		}
	}
	return fmt.Errorf("launchctl says that %s is loaded and does not run", m.Name(role))
}

// run runs a service tool, found in PATH.
func run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, toolLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: fixed tools, our own names
	cmd.WaitDelay = time.Second
	// Ctrl-C goes to the whole group of the terminal: a restart must not end halfway.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		said := strings.TrimSpace(string(out))
		return string(out), fmt.Errorf("%s %s: %w %s", name, strings.Join(args, " "), err, said)
	}
	return string(out), nil
}

// prepareLog creates the log, which launchd and systemd would leave readable,
// and returns where the next run starts writing.
func prepareLog(path string) (int64, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a folder
		return 0, err
	}
	f, err := nowait.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND) // a job can replace it
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return 0, err
	}
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// LastLines is the end of what was written to the log after since.
func LastLines(path string, since int64) string {
	f, err := nowait.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil {
		if info.Size() < since { // the program rotated it at start
			since = 0
		}
		since = max(since, info.Size()-4096)
	}
	b, err := io.ReadAll(io.NewSectionReader(f, since, 4096))
	b = bytes.TrimSpace(b)
	if err != nil || len(b) == 0 {
		return " (nothing was written to it)"
	}
	lines := strings.Split(string(b), "\n")
	return ", which ends with:\n" + strings.Join(lines[max(0, len(lines)-15):], "\n")
}

// TempDirs are the folders whose content does not last.
func TempDirs() []string {
	return []string{os.TempDir(), "/tmp", "/var/tmp", "/var/folders"}
}

// Program is the path a service can run: absolute, and leading neither into a
// temporary folder nor to what "go run" built. Links are judged by where they
// lead and kept: a package manager moves them to the new version.
func Program(path string, temp []string) (string, error) {
	given, err := filepath.Abs(path)
	if err == nil {
		path, err = filepath.EvalSymlinks(given)
	}
	if err != nil {
		return "", err
	}
	inside := func(dir string) bool {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			dir = resolved
		}
		return strings.HasPrefix(path, filepath.Clean(dir)+string(filepath.Separator))
	}
	// go run builds in the temporary folder or in the go-build cache.
	goRun := slices.ContainsFunc(strings.Split(path, string(filepath.Separator)), func(e string) bool {
		return strings.HasPrefix(e, "go-build")
	})
	if goRun || slices.ContainsFunc(temp, inside) {
		return "", fmt.Errorf("%s is a temporary program (a temporary folder, or \"go run\"): "+
			"install stormo in a folder that stays, then run it from there", path)
	}
	return given, nil
}

const envMarker = "__STORMO_ENV__"

// LoginEnv asks the user's login shell for its environment. It is interactive
// too: many set PATH only then.
func LoginEnv(ctx context.Context, shell string, limit time.Duration) (map[string]string, error) {
	if !filepath.IsAbs(shell) {
		return nil, errors.New("SHELL is not set")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// env, not $PATH: fish keeps it as a list.
	cmd := exec.CommandContext(ctx, shell, "-i", "-l", "-c", "echo; echo "+envMarker+"; /usr/bin/env") //nolint:gosec // G204: the user's shell
	// A session of its own: an interactive shell must not take the terminal, and
	// everything it started goes with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // it answered; a child kept the pipe
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s did not answer in %s", shell, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", shell, err)
	}
	_, after, found := strings.Cut(string(out), "\n"+envMarker+"\n")
	env := map[string]string{}
	for line := range strings.Lines(after) {
		if k, v, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "="); ok {
			env[k] = v
		}
	}
	if !found || env["PATH"] == "" {
		return nil, fmt.Errorf("%s gave no PATH", shell)
	}
	return env, nil
}
