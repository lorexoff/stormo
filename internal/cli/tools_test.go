package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/model"
)

// As on a node, the setup depends on the versions of the needed tools.
func TestLocalJobsGetTheToolVersions(t *testing.T) {
	l := newLocal(t)
	write(t, filepath.Join(l.app.Cwd, "stormo.yaml"), `project: example
setup: "true"
jobs:
  a: { run: "true", needs: { location: local, tools: { docker: "*" } } }
`, 0o644)
	l.want(model.ExitOK, "run", "a")
	b, err := os.ReadFile(filepath.Join(l.app.Home, "local-work", "example", "lane-0", "meta", "setup.json"))
	if err != nil || !strings.Contains(string(b), `"tools":{"docker":"29.0"}`) {
		t.Fatalf("setup recorded as %s, %v", b, err)
	}
}
