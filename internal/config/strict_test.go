package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadText(t *testing.T, text string) (*Project, *Services, error) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ProjectFile), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(root)
}

// A misspelt key must not switch a check off.
func TestLoadRejectsUnknownKeys(t *testing.T) {
	for key, text := range map[string]string{
		"require_executd": "project: p\njobs:\n  t:\n    suite: { type: pnpm-packages, require_executd: [x] }\n",
		"retyr":           "project: p\njobs:\n  t:\n    run: x\n    retyr: never\n",
		"reuse":           "project: p\njobs:\n  t:\n    run: x\n    reuse: true\n",
		"git":             "project: p\njobs:\n  t:\n    run: x\n    git: true\n",
		"signing":         "project: p\njobs:\n  t:\n    run: x\n    needs: { location: local, signing: true }\n",
		"snapshots":       "project: p\njobs:\n\n\nsnapshots: {}\n",
	} {
		_, _, err := loadText(t, text)
		if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "line ") {
			t.Errorf("%s: %v", key, err)
		}
	}
}

func TestLoadAcceptsAnEmptyFile(t *testing.T) {
	if _, _, err := loadText(t, "# nothing yet\n"); err != nil {
		t.Fatal(err)
	}
}

// The scheduler ignores what it does not know, so the job could leave here.
func TestValidateRejectsUnknownLocation(t *testing.T) {
	for location, ok := range map[string]bool{"": true, "local": true, "Local": false, "node": false} {
		p, s, err := loadText(t, "project: p\njobs:\n  t:\n    run: x\n    needs: { location: \""+location+"\" }\n")
		if err != nil {
			t.Fatal(err)
		}
		if errs := Validate(p, s, t.TempDir()); ok != (len(errs) == 0) || !ok && !errorsContain(errs, "location") {
			t.Errorf("%q: %v", location, errs)
		}
	}
}
