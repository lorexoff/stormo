package config

import (
	"slices"
	"testing"
)

// A job must not delete the caches that another one declares.
func TestEveryJobGetsTheCachesOfTheProject(t *testing.T) {
	p, _, err := loadText(t, `project: example
cache_dirs: [vendor, node_modules]
jobs:
  a: { run: "true", cache_dirs: [node_modules, ios/Pods] }
  b: { run: "true", cache_dirs: [.dart_tool] }
  c: { run: "true" }
`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".dart_tool", "ios/Pods", "node_modules", "vendor"}
	for name, j := range p.Jobs {
		if !slices.Equal(j.CacheDirs, want) {
			t.Errorf("job %s: %v", name, j.CacheDirs)
		}
	}
}
