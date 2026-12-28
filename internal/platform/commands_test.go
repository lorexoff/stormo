package platform

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
)

// What config takes for a tool is what a node finds the version of. A probe that is
// not in the list would be looked for as a command.
func TestToolsAreTheProbes(t *testing.T) {
	names := []string{"android-sdk"}
	for _, p := range probes {
		names = append(names, p.name)
	}
	slices.Sort(names)
	if !slices.Equal(names, config.Tools) {
		t.Errorf("probes %v, config.Tools %v", names, config.Tools)
	}
}

func TestCommandsAreLookedForAndNotRun(t *testing.T) {
	dir := bareMachine(t)
	ran := filepath.Join(t.TempDir(), "ran")
	fakeTool(t, dir, "psql", "echo x >"+ran)
	fakeTool(t, dir, "-x", "")
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeTool(t, sub, "hidden", "")
	if err := os.WriteFile(filepath.Join(dir, "text"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	got := Commands([]string{"psql", "initdb", "text", "sub", "hidden", "./hidden", "../psql", filepath.Join(dir, "psql"), "-x", ""})
	want := map[string]bool{"psql": true, "initdb": false, "text": false, "sub": false, "hidden": false}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the command was run")
	}
}
