package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// A command that cannot start says why, and is not a failure of
// the code.
func TestCommandThatCannotStart(t *testing.T) {
	inCwd := func(j config.Job, cwd string) config.Job { j.Cwd = cwd; return j }
	pnpm := config.Job{Suite: &config.Suite{Type: config.SuitePnpm, Filter: []string{"./libs/**"}}}
	tool := []string{"n1", "install it", "needs.tools", "stormo.yaml"}
	for name, c := range map[string]struct {
		job   config.Job
		setup string
		path  string
		cause model.Cause
		exit  int
		stage string
		want  []string
	}{
		"no cwd":          {job: inCwd(config.Job{Run: "true"}, "nope"), cause: model.CauseConfig, exit: model.ExitConfig, stage: StageRun, want: []string{"cwd", `"nope"`}},
		"cwd is a file":   {job: inCwd(config.Job{Run: "true"}, "package.json"), cause: model.CauseConfig, exit: model.ExitConfig, stage: StageRun, want: []string{"cwd", `"package.json"`}},
		"no cwd, suite":   {job: inCwd(junitJob("true"), "nope"), cause: model.CauseConfig, exit: model.ExitConfig, stage: StageRun, want: []string{"cwd", `"nope"`}},
		"no pnpm":         {job: pnpm, cause: model.CauseTool, exit: model.ExitInfra, stage: StageRun, want: append(tool, "pnpm")},
		"no shell":        {job: config.Job{Run: "true"}, path: "/nowhere", cause: model.CauseTool, exit: model.ExitInfra, stage: StageRun, want: append(tool, "sh ")},
		"no shell, suite": {job: junitJob("true"), path: "/nowhere", cause: model.CauseTool, exit: model.ExitInfra, stage: StageRun, want: append(tool, "sh ")},
		"no shell, setup": {job: config.Job{Run: "true"}, setup: "true", path: "/nowhere", cause: model.CauseTool, exit: model.ExitInfra, stage: StageSetup, want: append(tool, "sh ")},
		// What the shell does not find is in a command of the project.
		"127": {job: config.Job{Run: "no-such-program-here"}, cause: model.CauseCommand, exit: model.ExitJobFailed, stage: StageRun, want: []string{"code 127"}},
	} {
		t.Run(name, func(t *testing.T) {
			ws, req, log := request(t, suiteRepo(), c.job)
			req.Setup, req.Node = c.setup, "n1"
			if c.path == "" {
				c.path = "/usr/bin" + string(os.PathListSeparator) + "/bin"
			}
			t.Setenv("PATH", c.path)
			r := Run(context.Background(), ws, req)
			if r.Cause != c.cause || r.ExitCode != c.exit || r.Stage != c.stage {
				t.Fatalf("%+v\n%s", r, log)
			}
			for _, want := range c.want {
				if !strings.Contains(r.Reason, want) || !strings.Contains(r.Summary, want) {
					t.Errorf("%q lacks %q", r.Reason, want)
				}
			}
		})
	}
}

// A program that is there and cannot be started is told as it is.
func TestProgramThatCannotBeExecuted(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "pnpm"), []byte("not a program"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	r := runJob(t, suiteRepo(), config.Job{Suite: &config.Suite{Type: config.SuitePnpm, Filter: []string{"./libs/**"}}})
	if r.Cause != model.CauseTool || r.ExitCode != model.ExitInfra || !strings.Contains(r.Reason, "pnpm") || !strings.Contains(r.Reason, "exec format error") {
		t.Fatalf("%+v", r)
	}
}
