package cli

import (
	"path/filepath"
	"testing"

	"github.com/lorexoff/stormo/internal/model"
)

// Without a coordinator this machine looks by itself.
func TestLocalRunLooksForCommands(t *testing.T) {
	l := newLocal(t)
	write(t, filepath.Join(l.app.Cwd, "stormo.yaml"), `project: example
jobs:
  there: { run: "true", needs: { location: local, tools: { sh: "*", docker: "*" } } }
  gone: { run: "true", needs: { location: local, tools: { stormo-test-gone: "*" } } }
  versioned: { run: "true", needs: { location: local, tools: { sh: ">=5" } } }
`, 0o644)
	l.want(model.ExitOK, "run", "there")
	l.want(model.ExitNoNode, "run", "gone")
	contains(t, l.errs.String(), "this machine: stormo-test-gone is not in the PATH\n")
	l.want(model.ExitNoNode, "run", "versioned")
	contains(t, l.errs.String(), `Stormo knows no version of sh: write "*"`)
	l.want(model.ExitOK, "validate") // the other jobs of the file go on working
}

// The programs that the proposed commands start, and that a node does not find by itself.
func TestInitAsksForCommands(t *testing.T) {
	for want, files := range map[string]map[string]string{
		`needs: { tools: { python: "*", uv: "*" } }`:     {"pyproject.toml": "dependencies = [\"pytest\"]\n", "uv.lock": ""},
		`needs: { tools: { poetry: "*", python: "*" } }`: {"pyproject.toml": "dependencies = [\"pytest\"]\n", "poetry.lock": ""},
		`needs: { tools: { composer: "*", php: "*" } }`:  {"composer.json": `{"scripts":{"test":"phpunit"}}`},
	} {
		text, _ := valid(t, tree(t, files))
		contains(t, text, want)
	}
}
