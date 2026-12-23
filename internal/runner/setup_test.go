package runner

import (
	"context"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

func ran(log *lockedBuffer) int { return strings.Count(log.String(), "installing\n") }

func TestSetupRepeatsWhenANeededToolChanges(t *testing.T) {
	ws, req, log := request(t, files{"go.sum": "x"}, config.Job{Run: "true", Needs: config.Needs{Tools: map[string]string{"node": "*"}}})
	req.Setup = "echo installing"
	for i, step := range []struct {
		tools map[string]string
		want  int
	}{
		{map[string]string{"node": "24.1", "go": "1.26"}, 1},
		{map[string]string{"node": "24.1", "go": "1.27"}, 1},
		{map[string]string{"node": "24.2", "go": "1.27"}, 2},
	} {
		req.Tools = step.tools
		if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK || ran(log) != step.want {
			t.Fatalf("step %d: %d setups, %+v\n%s", i, ran(log), r, log)
		}
	}
}

func TestSetupOutsideTheCachesIsToldAndRepeated(t *testing.T) {
	job := config.Job{Run: "true", CacheDirs: []string{"node_modules"}}
	ws, req, log := request(t, files{"sub/x": "x"}, job)
	req.Setup = "echo installing; mkdir -p node_modules sub/gen a b c d; for d in node_modules sub/gen a b c d; do touch $d/f; done"
	for n := 1; n <= 2; n++ {
		r := Run(context.Background(), ws, req)
		if r.ExitCode != model.ExitOK || r.Stage != StageDone || r.Cause != model.CauseNone || ran(log) != n {
			t.Fatalf("%d setups, %+v\n%s", ran(log), r, log)
		}
		for what, text := range map[string]string{"warning": r.Warning, "summary": r.Summary, "log": log.String()} {
			if !strings.Contains(text, "cache_dirs in stormo.yaml: a, b, c, d, sub/gen\n") && !strings.HasSuffix(text, "cache_dirs in stormo.yaml: a, b, c, d, sub/gen") {
				t.Errorf("%s: %q", what, text)
			}
		}
	}

	req.Setup += "; mkdir e; touch e/f"
	if r := Run(context.Background(), ws, req); !strings.HasSuffix(r.Warning, ": a, b, c, d, e and 1 more") {
		t.Errorf("warning: %q", r.Warning)
	}
	req.Job.CacheDirs = []string{"node_modules", "a", "b", "c", "d", "e", "sub/gen"}
	before := ran(log)
	for range 2 {
		if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK || r.Warning != "" {
			t.Fatalf("got %+v", r)
		}
	}
	if got := ran(log) - before; got != 1 {
		t.Errorf("%d setups with every folder declared", got)
	}
}

func TestInterruptedSetupIsRepeated(t *testing.T) {
	ws, req, log := request(t, files{"go.sum": "x"}, config.Job{Run: "true"})
	good := "echo installing"
	req.Setup = good
	Run(context.Background(), ws, req)
	req.Setup = "exit 1"
	Run(context.Background(), ws, req)
	req.Setup = good
	Run(context.Background(), ws, req)
	if ran(log) != 2 {
		t.Fatalf("%d setups\n%s", ran(log), log)
	}
}

// A setup that gets another secret can produce something else. A new value is
// like a new password: it opens the same door.
func TestSetupRepeatsWhenItsSecretsChangeName(t *testing.T) {
	ws, req, log := request(t, files{"go.sum": "x"}, config.Job{Run: "true"})
	req.Setup = "echo installing"
	req.Secrets = map[string]string{"A": "one", "B": "two", "C": "three"}
	for i, step := range []struct {
		names []string
		want  int
	}{
		{nil, 1}, {[]string{"A"}, 2}, {[]string{"A"}, 2}, {[]string{"A", "B"}, 3}, {[]string{"B", "A", "B"}, 3}, {[]string{"B", "C"}, 4}, {nil, 5},
	} {
		req.Job.ProjectSetupSecrets = step.names
		req.Secrets["A"] += "x"
		req.Job.Secrets = []string{"C"}[:i%2] // those of the job do not count
		if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK || ran(log) != step.want {
			t.Fatalf("step %d: %d setups, want %d, %+v\n%s", i, ran(log), step.want, r, log)
		}
	}
}

// The files that setup.inputs declares reach the key of the setup.
func TestSetupRepeatsWhenADeclaredInputChanges(t *testing.T) {
	ws, req, log := request(t, files{"deps/list": "one"}, config.Job{Run: "true", ProjectSetupInputs: []string{"deps"}})
	req.Setup = "echo installing"
	for i, content := range []string{"one", "one", "two"} {
		req.Manifest, req.Fetch = files{"deps/list": content}.manifest()
		if r := Run(t.Context(), ws, req); r.ExitCode != 0 {
			t.Fatal(r.Summary, log)
		}
		if want := []int{1, 1, 2}[i]; ran(log) != want {
			t.Fatalf("run %d: setup ran %d times, want %d", i, ran(log), want)
		}
	}
}

// The next job gets the file back, so the setup must run again for it.
func TestSetupThatChangesTheProjectIsToldAndRepeated(t *testing.T) {
	ws, req, log := request(t, files{"conf.txt": "base\n"}, config.Job{Run: "grep generated conf.txt"})
	req.Setup = "echo installing; echo generated >>conf.txt"
	for i := 1; i <= 2; i++ {
		r := Run(t.Context(), ws, req)
		if r.ExitCode != 0 || !strings.Contains(r.Warning, "conf.txt") || ran(log) != i {
			t.Fatalf("run %d: exit %d, warning %q, setup ran %d times", i, r.ExitCode, r.Warning, ran(log))
		}
	}
}

// A value that is only to be hidden is not given to anybody: neither to a
// command nor to what decides whether the setup is done.
func TestHiddenValuesAreNotGiven(t *testing.T) {
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: `env; echo "it is t0ken&1, t0ken%261 and t0ken&amp;1"; exit 3`})
	req.Setup = "env"
	for _, hide := range [][]string{{"t0ken&1"}, {"t0ken&1", "another"}, {"t0ken&1"}} {
		req.Hide = hide
		if r := Run(t.Context(), ws, req); r.ExitCode != 1 || strings.Contains(r.Reason+r.Summary, "t0ken") {
			t.Fatalf("%+v", r)
		}
	}
	got := log.String()
	if n := strings.Count(got, "it is ***, *** and ***\n"); n != 3 || strings.Contains(got, "t0ken") {
		t.Errorf("hidden %d times:\n%s", n, got)
	}
	if strings.Contains(got, "=***") {
		t.Errorf("a command got it:\n%s", got)
	}
	if n := strings.Count(got, "project setup"); n != 1 {
		t.Errorf("the setup ran %d times", n)
	}
}
