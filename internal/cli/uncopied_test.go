package cli

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

// git runs git in dir, away from the user's configuration.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return string(out)
}

// fakePnpm runs a package's suite: the test of libs/core fails, the others pass.
func fakePnpm(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "pnpm"), `#!/bin/sh
result=
[ "$2" = ./libs/core ] && result='<failure message="broken"/>'
for a in "$@"; do case "$a" in --outputFile.junit=*)
  echo "<testsuites><testsuite><testcase classname=\"a.test.ts\" name=\"t\">$result</testcase></testsuite></testsuites>" > "${a#*=}" ;;
esac; done
[ -z "$result" ]
`, 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

const suiteYAML = `project: example
jobs:
  test:
    needs: { location: local }
    suite: { type: pnpm-packages, filter: ["./libs/*"] }
`

// suiteProject has two passing or failing packages under libs; core is what
// place makes of libs/core.
func suiteProject(t *testing.T, place string) *local {
	t.Helper()
	fakePnpm(t)
	l := newLocal(t)
	root := l.app.Cwd
	write(t, filepath.Join(root, "stormo.yaml"), suiteYAML, 0o600)
	for _, p := range []string{"libs/ok", "libs/core"} {
		write(t, filepath.Join(root, p, "package.json"), `{"name":"p","scripts":{"test":"vitest run"}}`, 0o600)
		write(t, filepath.Join(root, p, "a.test.ts"), "x", 0o600)
	}
	core := filepath.Join(root, "libs", "core")
	switch place {
	case "submodule", "nested repository":
		git(t, core, "init", "-q")
		git(t, core, "add", "-A")
		git(t, core, "commit", "-qm", "c")
		if place == "submodule" {
			git(t, root, "add", "libs/core")
		}
	case "ignored":
		write(t, filepath.Join(root, ".gitignore"), "libs/core/\n", 0o600)
	}
	return l
}

// Failing tests in a package that is not copied must never give a success.
func TestPackagesThatAreNotCopiedAreRefused(t *testing.T) {
	for _, place := range []string{"submodule", "nested repository", "ignored"} {
		t.Run(place, func(t *testing.T) {
			l := suiteProject(t, place)
			for _, args := range [][]string{{"validate"}, {"run", "test"}} {
				l.want(model.ExitConfig, args...)
				contains(t, l.errs.String(), "libs/core")
			}
			if place != "ignored" {
				contains(t, l.errs.String(), "snapshot.exclude")
			}
			// Leaving it out of the copy does not leave it out of the verdict.
			write(t, filepath.Join(l.app.Cwd, "stormo.yaml"), suiteYAML+"snapshot: { exclude: [\"libs/core/**\", \"libs/core\"] }\n", 0o600)
			for _, args := range [][]string{{"validate"}, {"run", "test"}} {
				l.want(model.ExitConfig, args...)
				contains(t, l.errs.String(), "libs/core/package.json is not copied")
			}
		})
	}
}

// Without a package left out of the copy, the failing test is seen.
func TestCopiedPackagesAreAllCounted(t *testing.T) {
	l := suiteProject(t, "plain")
	l.want(model.ExitOK, "validate")
	l.want(model.ExitJobFailed, "run", "test")
	contains(t, l.out.String(), "2 tests executed, 1 failed")
}

// A submodule that the suite does not select can be left out.
func TestUnrelatedSubmoduleCanBeExcluded(t *testing.T) {
	l := suiteProject(t, "plain")
	root := l.app.Cwd
	lib := filepath.Join(root, "vendor", "lib")
	write(t, filepath.Join(lib, "a.c"), "x", 0o600)
	git(t, lib, "init", "-q")
	git(t, lib, "add", "-A")
	git(t, lib, "commit", "-qm", "c")
	git(t, root, "add", "vendor/lib")
	l.want(model.ExitConfig, "run", "test")
	contains(t, l.errs.String(), "vendor/lib")
	write(t, filepath.Join(root, "stormo.yaml"), suiteYAML+"snapshot: { exclude: [vendor/lib] }\n", 0o600)
	l.want(model.ExitOK, "validate")
	l.want(model.ExitJobFailed, "run", "test") // libs/core still fails
}

func TestSnapshotExcludeIsValidated(t *testing.T) {
	l := newLocal(t)
	for _, pattern := range []string{`""`, "/etc", "../x", "a/../../x", `'a\b'`} {
		write(t, filepath.Join(l.app.Cwd, "stormo.yaml"),
			"project: example\njobs: { lint: { run: echo } }\nsnapshot: { exclude: ["+pattern+"] }\n", 0o600)
		l.want(model.ExitConfig, "validate")
		contains(t, l.errs.String(), "snapshot.exclude")
	}
}

// A tracked test certificate is copied once the project says so.
func TestSnapshotAllowFromTheProjectFile(t *testing.T) {
	l := newLocal(t)
	root := l.app.Cwd
	write(t, filepath.Join(root, "test", "ca.pem"), "public", 0o600)
	git(t, root, "add", "-A")
	l.want(model.ExitConfig, "validate")
	yaml := "project: example\nsnapshot: { allow: [test/ca.pem] }\njobs:\n  t: { run: \"test -f test/ca.pem\", needs: { location: local } }\n"
	write(t, filepath.Join(root, "stormo.yaml"), yaml, 0o600)
	l.want(model.ExitOK, "validate")
	l.want(model.ExitOK, "run", "t")
}

// A report pattern over files of the project is refused before anything runs.
func TestReportPatternOverTheProject(t *testing.T) {
	l := newLocal(t)
	root := l.app.Cwd
	write(t, filepath.Join(root, "testdata", "a.xml"), "<testsuite/>", 0o600)
	write(t, filepath.Join(root, "stormo.yaml"), "project: example\njobs:\n  t:\n    needs: { location: local }\n"+
		"    suite: { type: junit, run: \"true\", reports: [\"**/*.xml\"] }\n", 0o600)
	for _, args := range [][]string{{"validate"}, {"run", "t"}} {
		l.want(model.ExitConfig, args...)
		contains(t, l.errs.String(), "**/*.xml", "testdata/a.xml")
	}
}

// A setup input that matches no file of the copy protects nothing.
func TestValidateRefusesASetupInputThatMatchesNothing(t *testing.T) {
	l := newLocal(t)
	root := l.app.Cwd
	write(t, filepath.Join(root, "deps", "list"), "x", 0o600)
	yaml := func(inputs string) {
		write(t, filepath.Join(root, "stormo.yaml"), "project: example\nsetup: { run: \"true\", inputs: ["+inputs+"] }\njobs: { lint: { run: echo } }\n", 0o600)
	}
	yaml("deps")
	l.want(model.ExitOK, "validate")
	yaml("deps, missing/**")
	l.want(model.ExitConfig, "validate")
	contains(t, l.errs.String(), "setup.inputs", "missing/**")
}

// Each folder has its own index, in the home of Stormo and only for its user.
func TestValidateKeepsAnIndex(t *testing.T) {
	l := newLocal(t)
	root, err := filepath.EvalSymlinks(l.app.Cwd)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2100 * time.Millisecond) // younger files are not kept
	if code := l.app.Run(t.Context(), []string{"validate"}); code != model.ExitOK {
		t.Fatalf("exit %d: %s", code, l.errs)
	}
	index := filepath.Join(l.app.Home, "cache", "index", fmt.Sprintf("%x", sha256.Sum256([]byte(root))))
	info, err := os.Stat(index)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("got %v %v", info, err)
	}
}
