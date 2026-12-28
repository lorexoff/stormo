// Package platform finds out what a macOS or Linux machine can do, so nothing
// about a node is entered by hand.
package platform

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// probeTimeout bounds every external command. Tests lower it.
var probeTimeout = 10 * time.Second

// maxProbes is how many probes run at the same time.
const maxProbes = 4

type probe struct {
	name string
	bin  string
	args []string
	re   *regexp.Regexp
}

var (
	semver      = regexp.MustCompile(`(\d+\.\d+(?:\.\d+)?)`)
	javaVersion = regexp.MustCompile(`version "(\d+(?:\.\d+)*)`) // "21" has no dot
	version     = []string{"--version"}
)

var probes = []probe{
	{"node", "node", version, semver},
	{"pnpm", "pnpm", version, semver},
	{"java", "java", []string{"-version"}, javaVersion},
	{"flutter", "flutter", version, semver},
	{"xcode", "xcodebuild", []string{"-version"}, semver},
	{"docker", "docker", version, semver},
	{"rust", "rustc", version, semver},
	{"php", "php", version, semver},
	{"go", "go", []string{"version"}, semver},
	{"python", "python3", version, semver},
	{"ruby", "ruby", version, semver},
	{"gradle", "gradle", version, semver},
	{"maven", "mvn", version, semver},
	{"dotnet", "dotnet", version, semver},
	{"bun", "bun", version, semver},
	{"deno", "deno", version, semver},
	{"cargo", "cargo", version, semver},
}

// output runs a command in its own process group and kills the whole group
// after probeTimeout, reported as context.DeadlineExceeded.
func output(ctx context.Context, name string, args ...string) (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: fixed probes
	// Away from any project: go and pnpm switch version by the files around them.
	cmd.Dir = "/"
	// What a job gets: a tool that needs more than that is of no use to it. The
	// parsers expect a decimal point and English labels.
	cmd.Env = append(JobEnv(os.Environ()), "LC_ALL=C")
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	switch {
	case errors.Is(err, exec.ErrWaitDelay): // exited 0, a child kept the pipes
		err = nil
	case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		err = context.DeadlineExceeded
	}
	return out.String(), errOut.String(), err
}

// toolVersion is empty when the tool is missing or broken, the latter logged.
// One too slow to answer is still there, with an unknown version.
func toolVersion(ctx context.Context, p probe) string {
	bin, err := exec.LookPath(p.bin)
	if err != nil {
		return ""
	}
	stdout, stderr, err := output(ctx, bin, p.args...)
	if errors.Is(err, context.DeadlineExceeded) {
		return model.Unknown
	}
	if err != nil {
		slog.Warn("dropping tool", "tool", p.name, "error", err, "output", strings.TrimSpace(stderr))
		return ""
	}
	if m := p.re.FindStringSubmatch(stdout + stderr); m != nil {
		return m[1]
	}
	slog.Warn("dropping tool", "tool", p.name, "error", "no version in its output")
	return ""
}

func androidSDK() string {
	for _, env := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		root := os.Getenv(env)
		if root == "" {
			continue
		}
		tools := filepath.Join(root, "platform-tools")
		if info, err := os.Stat(tools); err != nil || !info.IsDir() { //nolint:gosec // G703: the SDK is wherever the user says
			continue
		}
		b, _ := os.ReadFile(filepath.Join(tools, "source.properties")) //nolint:gosec // G304: fixed file inside the SDK
		for line := range strings.Lines(string(b)) {
			if key, value, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "Pkg.Revision" {
				return strings.TrimSpace(value)
			}
		}
		return model.Unknown
	}
	return ""
}

func devices(ctx context.Context) []string {
	bin, err := exec.LookPath("xcrun")
	if err != nil {
		return nil
	}
	// Command Line Tools ship xcrun without simctl: such a Mac has no simulators.
	_, _, err = output(ctx, bin, "--find", "simctl")
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil
	}
	var stdout string
	if err == nil {
		stdout, _, err = output(ctx, bin, "simctl", "list", "devices", "available", "-j")
	}
	if err != nil {
		slog.Warn("cannot list devices", "command", "simctl", "error", err)
		return []string{model.Unknown}
	}
	return parseSimctl([]byte(stdout))
}

// diskFree is for the disk that holds the home directory.
func diskFree() (uint64, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, err
	}
	return DiskFree(home)
}

func osName() string {
	if runtime.GOOS == "darwin" {
		return "macos"
	}
	return runtime.GOOS
}

// Detect reports the whole machine. It is slow: tool versions cost seconds, so
// the agent runs it rarely and uses Refresh for each heartbeat.
func Detect(ctx context.Context) model.NodeInfo {
	info := model.NodeInfo{
		OS:    []string{osName()},
		Arch:  runtime.GOARCH,
		CPUs:  runtime.NumCPU(),
		Tools: map[string]string{},
		OnAC:  true, // an unreadable power state must not rule the node out
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxProbes)
	run := func(f func()) {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			f()
		}()
	}
	for _, p := range probes {
		run(func() {
			if v := toolVersion(ctx, p); v != "" {
				mu.Lock()
				defer mu.Unlock()
				info.Tools[p.name] = v
			}
		})
	}
	run(func() { info.Devices = devices(ctx) })
	wg.Wait()
	if v := androidSDK(); v != "" {
		info.Tools["android-sdk"] = v
	}
	return Refresh(ctx, info)
}

// Refresh returns a copy of info with the values that change between
// heartbeats. What cannot be read keeps its previous value.
func Refresh(ctx context.Context, info model.NodeInfo) model.NodeInfo {
	info.OS = slices.Clone(info.OS)
	info.Devices = slices.Clone(info.Devices)
	info.PowerIssues = slices.Clone(info.PowerIssues)
	info.Tools = maps.Clone(info.Tools)

	keep(&info.RAMBytes, "total memory")(totalRAM(ctx))
	keep(&info.RAMFree, "free memory")(freeRAM(ctx))
	keep(&info.DiskFree, "free disk")(diskFree())
	keep(&info.Load, "load")(loadAverage(ctx))
	if onAC, issues, err := power(ctx); err != nil {
		slog.Warn("cannot read resource", "resource", "power", "error", err)
	} else {
		info.OnAC, info.PowerIssues = onAC, issues
	}
	info.DockerRunning = info.Tools["docker"] != "" && dockerRunning(ctx)
	return info
}

// Commands tells which names are a program in the PATH that jobs get, which is that of
// this process. It only looks, and never for a name that is a path or an option.
func Commands(names []string) map[string]bool {
	found := make(map[string]bool, len(names))
	for _, name := range names {
		if config.ValidCommand(name) {
			_, err := exec.LookPath(name)
			found[name] = err == nil
		}
	}
	return found
}

func keep[T any](dst *T, resource string) func(T, error) {
	return func(v T, err error) {
		if err != nil {
			slog.Warn("cannot read resource", "resource", resource, "error", err)
			return
		}
		*dst = v
	}
}
