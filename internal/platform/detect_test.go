package platform

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

// bareMachine hides every tool of the host and returns the PATH to fill.
func bareMachine(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("ANDROID_HOME", "")
	t.Setenv("ANDROID_SDK_ROOT", "")
	return dir
}

func fakeTool(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // G306: the fake must be executable
		t.Fatal(err)
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &b
}

func shortProbes(t *testing.T) {
	t.Helper()
	old := probeTimeout
	probeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { probeTimeout = old })
}

func TestDetectDevices(t *testing.T) {
	dir := bareMachine(t)
	full := probeTimeout
	shortProbes(t)
	short := probeTimeout
	if got := Detect(context.Background()).Devices; len(got) != 0 {
		t.Fatalf("without xcrun: %v", got)
	}
	found := `[ "$1" = --find ] && echo /x/simctl && exit 0
`
	for _, tc := range []struct {
		name, body string
		want       []string
		warns      bool
	}{
		{"no simctl", `echo 'unable to find utility "simctl"' >&2; exit 72`, nil, false},
		{"find too slow", "/bin/sleep 60", []string{model.Unknown}, true},
		{"list fails", found + "exit 1", []string{model.Unknown}, true},
		{"list too slow", found + "/bin/sleep 60", []string{model.Unknown}, true},
		{"answers", found + `echo '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"state":"Shutdown","isAvailable":true}]}}'`, []string{"ios-simulator"}, false},
	} {
		fakeTool(t, dir, "xcrun", tc.body)
		// Only the slow cases get the short limit: the first start of a new
		// script can take longer than that.
		probeTimeout = full
		if strings.Contains(tc.body, "sleep") {
			probeTimeout = short
		}
		logs := captureLogs(t)
		if got := Detect(context.Background()).Devices; !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v", tc.name, got)
		}
		warned := strings.Contains(logs.String(), "level=WARN") && strings.Contains(logs.String(), "simctl")
		if warned != tc.warns {
			t.Errorf("%s: logs %q", tc.name, logs)
		}
	}
}

func TestDetectReportsThisMachine(t *testing.T) {
	bareMachine(t)
	info := Detect(context.Background())
	wantOS := map[string]string{"darwin": "macos", "linux": "linux"}[runtime.GOOS]
	if info.CPUs == 0 || info.RAMBytes == 0 || info.RAMFree == 0 || info.DiskFree == 0 ||
		!slices.Equal(info.OS, []string{wantOS}) || info.Arch != runtime.GOARCH {
		t.Fatalf("got %+v", info)
	}
	if len(info.Tools) != 0 || info.DockerRunning {
		t.Fatalf("tools on a bare machine: %+v", info)
	}
}

func TestDetectParsesVersions(t *testing.T) {
	dir := bareMachine(t)
	fakeTool(t, dir, "go", `[ "$1" = version ] && echo 'go version go1.27.5 darwin/arm64'`)
	fakeTool(t, dir, "node", `echo v24.22.0`)
	fakeTool(t, dir, "java", `echo 'openjdk version "21" 2023-09-19' >&2`)
	fakeTool(t, dir, "python3", `echo 'Python 3.14.1'`)
	fakeTool(t, dir, "mvn", `echo 'Apache Maven 3.9.9 (abc)'`)
	fakeTool(t, dir, "xcodebuild", `echo 'Xcode 27.1'`)
	fakeTool(t, dir, "ruby", `exit 1`) // a stub without the real tool is absent
	fakeTool(t, dir, "php", `echo hello`)
	logs := captureLogs(t)
	got := Detect(context.Background()).Tools
	for _, tool := range []string{"ruby", "php"} {
		if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "tool="+tool) {
			t.Errorf("dropped %s not logged: %s", tool, logs)
		}
	}
	want := map[string]string{"go": "1.27.5", "node": "24.22.0", "java": "21", "python": "3.14.1", "maven": "3.9.9", "xcode": "27.1"}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestDetectAndroidSDK(t *testing.T) {
	bareMachine(t)
	sdk := t.TempDir()
	t.Setenv("ANDROID_SDK_ROOT", sdk)
	if v, ok := Detect(context.Background()).Tools["android-sdk"]; ok {
		t.Fatalf("present without platform-tools: %q", v)
	}
	put(t, filepath.Join(sdk, "platform-tools", "source.properties"), "Pkg.UserSrc=false\nPkg.Revision=36.0.1\n")
	if got := Detect(context.Background()).Tools["android-sdk"]; got != "36.0.1" {
		t.Fatalf("got %q", got)
	}
}

func TestDockerNotRunningIsReported(t *testing.T) {
	dir := bareMachine(t)
	fakeTool(t, dir, "docker", `[ "$1" = --version ] && echo 'Docker version 29.0.1, build abc' && exit 0
exit 1`)
	info := Detect(context.Background())
	if info.DockerRunning || info.Tools["docker"] != "29.0.1" {
		t.Fatalf("got %+v", info)
	}
	fakeTool(t, dir, "docker", `echo 29.0.1`)
	if !Refresh(context.Background(), info).DockerRunning {
		t.Fatal("running daemon not reported")
	}
}

func TestRefreshReturnsACopy(t *testing.T) {
	bareMachine(t)
	info := Detect(context.Background())
	info.Tools["node"] = "24.0.0"
	got := Refresh(context.Background(), info)
	got.Tools["node"] = "changed"
	got.OS[0] = "changed"
	if info.Tools["node"] != "24.0.0" || info.OS[0] == "changed" {
		t.Fatalf("input changed: %+v", info)
	}
}

// atOnce is how many fake tools were running at the same time, at most.
func atOnce(t *testing.T, log string) (most int) {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	running := 0
	for _, event := range strings.Fields(string(b)) {
		if event == "start" {
			running++
		} else {
			running--
		}
		most = max(most, running)
	}
	return most
}

func TestProbesRunTogether(t *testing.T) {
	dir := bareMachine(t)
	log := filepath.Join(t.TempDir(), "events")
	for _, p := range probes {
		// Each ends once a second one has started, and after 5 s without: the
		// overlap does not depend on how loaded this machine is.
		fakeTool(t, dir, p.bin, `echo start >>'`+log+`'
i=0
while [ "$(/usr/bin/grep -c start '`+log+`')" -lt 2 ] && [ $i -lt 100 ]; do /bin/sleep 0.05; i=$((i+1)); done
echo end >>'`+log+`'
echo 1.0.0`)
	}
	Detect(context.Background())
	if most := atOnce(t, log); most < 2 || most > maxProbes {
		t.Fatalf("%d probes ran at once, want 2 to %d", most, maxProbes)
	}
}

func TestProbeTimeout(t *testing.T) {
	dir := bareMachine(t)
	shortProbes(t)
	for _, p := range probes {
		fakeTool(t, dir, p.bin, "/bin/sleep 60")
	}
	start := time.Now()
	info := Detect(context.Background())
	took := time.Since(start)
	// All at once would beat this bound: at most four run together.
	waves := time.Duration((len(probes) + maxProbes - 1) / maxProbes)
	if took < waves*probeTimeout {
		t.Fatalf("Detect took %s", took)
	}
	for _, p := range probes {
		if info.Tools[p.name] != model.Unknown {
			t.Fatalf("%s: got %q", p.name, info.Tools[p.name])
		}
	}
}

// macOS prints "1,25" for the load under a locale with a decimal comma.
func TestCommandsRunInTheCLocale(t *testing.T) {
	t.Setenv("LC_ALL", "it_IT.UTF-8")
	stdout, _, err := output(context.Background(), "/bin/sh", "-c", `echo "$LC_ALL"`)
	if err != nil || stdout != "C\n" {
		t.Fatalf("%q %v", stdout, err)
	}
}

// A tool that works only with a variable that jobs do not get
// would fail in every job.
func TestToolsAreDetectedAsJobsSeeThem(t *testing.T) {
	dir := bareMachine(t)
	t.Setenv("RUSTUP_HOME", "/opt/rustup")
	t.Setenv("JAVA_HOME", "/opt/java")
	fakeTool(t, dir, "rustc", `[ -n "$RUSTUP_HOME" ] && echo 'rustc 1.92.0' && exit 0
echo 'no default toolchain' >&2
exit 1`)
	fakeTool(t, dir, "java", `[ -n "$JAVA_HOME" ] && echo 'openjdk version "21"' >&2`)
	logs := captureLogs(t)
	if got := Detect(context.Background()).Tools; !maps.Equal(got, map[string]string{"java": "21"}) {
		t.Errorf("got %v", got)
	}
	if !strings.Contains(logs.String(), "tool=rust") || !strings.Contains(logs.String(), "no default toolchain") {
		t.Errorf("logs %q", logs)
	}
}
