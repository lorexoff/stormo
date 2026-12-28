package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// noGitConfig keeps the configuration of who runs the tests from their jobs.
func noGitConfig(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
}

func TestGitTellsWhatTheJobChanged(t *testing.T) {
	noGitConfig(t)
	const check = "git diff --exit-code && test -z \"$(git status --porcelain)\""
	ws, req, log := request(t, files{"sub/a": "x\n", "b": "y\n"}, config.Job{Cwd: "sub", CacheDirs: []string{"deps"}})
	req.Setup = "mkdir -p deps && touch deps/x"
	for _, step := range []struct {
		name, run string
		code      int
	}{
		{"clean", check, model.ExitOK},
		{"changed", "echo more >>a && git diff --exit-code", model.ExitJobFailed},
		{"clean again", check, model.ExitOK},
		{"without .git", "rm -rf ../.git && ! git diff --exit-code HEAD", model.ExitOK},
		{"clean after that", check, model.ExitOK},
	} {
		req.Job.Run = step.run
		if r := Run(context.Background(), ws, req); r.ExitCode != step.code || r.Warning != "" {
			t.Fatalf("%s: got %+v\n%s", step.name, r, log)
		}
	}
}

// "stormo update" refuses to run where it would end with the agent.
func TestEveryCommandKnowsThatItIsAJob(t *testing.T) {
	show := func(who string) string { return `echo "` + who + ` ${STORMO_JOB-none}"` }
	ws, req, log := request(t, files{"a": "x"}, config.Job{Setup: show("jobsetup"), Run: show("run")})
	req.Setup = show("setup")
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("got %+v\n%s", r, log)
	}
	for _, want := range []string{"\nsetup true\n", "\njobsetup true\n", "\nrun true\n"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("missing %q in:\n%s", want, log)
		}
	}
}

func TestJobKnowsItsCommit(t *testing.T) {
	show := func(who string) string {
		return `echo "` + who + ` ${STORMO_COMMIT-none} ${STORMO_DIRTY-none}"`
	}
	commit := strings.Repeat("ab", 20)
	for _, c := range []struct {
		name, commit string
		dirty        bool
		env          map[string]string
		want         string
	}{
		{"clean", commit, false, nil, commit + " false"},
		{"changed", commit, true, nil, commit + " true"},
		{"not known", "", true, nil, "none none"},
		{"set by the job", commit, true, map[string]string{"STORMO_COMMIT": "mine"}, "mine true"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ws, req, log := request(t, files{"a": "x"}, config.Job{Setup: show("jobsetup"), Run: show("run"), Env: c.env})
			req.Setup, req.Commit, req.Dirty = show("setup"), c.commit, c.dirty
			if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
				t.Fatalf("got %+v\n%s", r, log)
			}
			for _, want := range []string{"\nsetup none none\n", "\njobsetup " + c.want + "\n", "\nrun " + c.want + "\n"} {
				if !strings.Contains(log.String(), want) {
					t.Errorf("missing %q in:\n%s", want, log)
				}
			}
		})
	}
}

// A setup that installs git hooks, as husky does if it finds a repository, runs once.
func TestSetupWithHuskyLasts(t *testing.T) {
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: `echo "job ${HUSKY-unset}"`, CacheDirs: []string{"deps"}})
	req.Setup = `echo "setup ran"; mkdir -p deps; [ "$HUSKY" = 0 ] || { mkdir -p .husky/_ && touch .husky/_/h; }`
	for range 2 {
		if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK || r.Warning != "" {
			t.Fatalf("got %+v\n%s", r, log)
		}
	}
	if n := strings.Count(log.String(), "\nsetup ran\n"); n != 1 {
		t.Errorf("the setup ran %d times\n%s", n, log)
	}
	if !strings.Contains(log.String(), "\njob unset\n") {
		t.Errorf("the job is not told what is only for the setup:\n%s", log)
	}
}

func TestGitIsNoArtifact(t *testing.T) {
	job := config.Job{Run: "mkdir -p lib/.git && touch lib/.git/x", Artifacts: []string{"**"}}
	ws, req, log := request(t, files{"a": "x"}, job)
	r := Run(context.Background(), ws, req)
	if want := []string{"a", "lib/.git/x"}; !slices.Equal(r.Artifacts, want) {
		t.Errorf("got %q, want %q\n%s", r.Artifacts, want, log)
	}
	req.Job.Artifacts = []string{"./.git/HEAD", "**/.git/config"}
	r = Run(context.Background(), ws, req)
	if want := []string{".git/HEAD", ".git/config"}; r.ExitCode != model.ExitOK || !slices.Equal(r.Artifacts, want) {
		t.Errorf("got %+v, want %q", r, want)
	}
}

// A job never runs without the repository that it expects.
func TestNoGitNoJob(t *testing.T) {
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: "echo ran"})
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("got %+v\n%s", r, log)
	}
	// Another content with the old date: Sync trusts the date, Git reads.
	name := filepath.Join(ws.Dir(), "a")
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(os.WriteFile(name, []byte("y"), 0o700), os.Chtimes(name, info.ModTime(), info.ModTime()),
		os.RemoveAll(filepath.Join(filepath.Dir(ws.Dir()), "meta", "git")))
	if err != nil {
		t.Fatal(err)
	}
	r := Run(context.Background(), ws, req)
	if r.ExitCode != model.ExitInfra || r.Stage != StageSync || r.Cause != model.CauseSync || strings.Count(log.String(), "\nran\n") != 1 {
		t.Errorf("got %+v\n%s", r, log)
	}
}
