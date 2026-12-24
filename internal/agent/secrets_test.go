package agent

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/runner"
)

func secret(t *testing.T, cfg Config, project, lines string) {
	t.Helper()
	must(t, os.MkdirAll(cfg.SecretsDir, 0o700))
	must(t, os.WriteFile(secretsFile(cfg.SecretsDir, project), []byte(lines), 0o600))
}

// reports waits until the node says it has exactly these secrets of a project.
func (c *coordinator) reports(project string, names ...string) {
	c.t.Helper()
	eventually(c.t, "the secrets of "+project, func() bool {
		b := c.beats()
		return len(b) > 0 && slices.Equal(b[len(b)-1].Info.Secrets[project], names)
	})
}

// Two projects on one node, each with its own secrets.
func TestJobsGetOnlyTheirOwnSecrets(t *testing.T) {
	t.Setenv("OF_THE_AGENT", "s3cr3t-agent")
	c := newCoordinator(t)
	cfg := c.config()
	secret(t, cfg, "example", "EXAMPLE_KEY=s3cr3t-1\nEXAMPLE_UNASKED=s3cr3t-2\n")
	secret(t, cfg, "other", "OTHER_KEY=s3cr3t-3\n")
	c.start(cfg)
	c.reports("example", "EXAMPLE_KEY", "EXAMPLE_UNASKED")
	c.reports("other", "OTHER_KEY")
	for project, name := range map[string]string{"example": "EXAMPLE_KEY", "other": "OTHER_KEY"} {
		id := c.submitFor(project, config.Job{Run: "env", Secrets: []string{name}})
		if j := c.finished(id); j.State != model.JobSucceeded {
			t.Fatalf("%s: got %s %+v", project, j.State, j.Outcome)
		}
		log := c.file(id, "log")
		if !strings.Contains(log, name+"=***\n") {
			t.Errorf("%s: its secret is missing:\n%s", project, log)
		}
		for _, no := range []string{"EXAMPLE_KEY", "EXAMPLE_UNASKED", "OTHER_KEY", "OF_THE_AGENT", "s3cr3t"} {
			if no != name && strings.Contains(log, no) {
				t.Errorf("%s: the job sees %s", project, no)
			}
		}
	}

	// What one project asks for tells nothing about the other.
	st, err := c.core.Status(t.Context())
	must(t, err)
	if len(st.Nodes) != 1 || st.Nodes[0].Info.Secrets != nil {
		t.Errorf("the status shows the secrets of all projects: %+v", st.Nodes)
	}
	// Only names leave the file.
	for _, dir := range []string{c.data, cfg.SpoolDir} {
		must(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil // the spool changes
			}
			if b, _ := os.ReadFile(path); strings.Contains(string(b), "s3cr3t") {
				t.Errorf("a value is in %s", path)
			}
			return nil
		}))
	}
}

func TestSecretsAreReadAgain(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	var log lockedBuffer
	cfg.Log = newTextLog(&log)
	c.start(cfg)
	c.reports("example")
	secret(t, cfg, "example", "KEY=one\n")
	c.reports("example", "KEY")
	// A file that others can read is as good as none, and does not stop the rest.
	secret(t, cfg, "other", "KEY=two\n")
	must(t, os.Chmod(secretsFile(cfg.SecretsDir, "example"), 0o644))
	c.reports("other", "KEY")
	c.reports("example")
	n := len(c.beats())
	eventually(t, "more heartbeats", func() bool { return len(c.beats()) > n+10 })
	if got := strings.Count(log.String(), "chmod 600"); got != 1 {
		t.Errorf("logged %d times:\n%s", got, log.String())
	}
}

func TestSecretGoneBeforeTheStart(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	secret(t, cfg, "example", "KEY=x\nSETUP_KEY=y\n")
	c.start(cfg)
	c.reports("example", "KEY", "SETUP_KEY")
	c.hook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/confirm") {
			secret(t, cfg, "example", "KEY=x\n")
		}
		return false
	})
	ran := filepath.Join(t.TempDir(), "ran")
	j := c.finished(c.submit(config.Job{Run: "touch " + ran, Secrets: []string{"KEY"}, ProjectSetupSecrets: []string{"SETUP_KEY"}}))
	o := j.Outcome
	if j.State != model.JobFailed || o.Cause != model.CauseConfig || o.ExitCode != model.ExitConfig || o.Stage != runner.StageSetup {
		t.Fatalf("got %s %+v", j.State, o)
	}
	if want := "secret SETUP_KEY missing: add it to " + secretsFile(cfg.SecretsDir, "example"); !strings.Contains(o.Reason, want) {
		t.Errorf("reason %q", o.Reason)
	}
	if exists(ran) {
		t.Error("the job started")
	}
}

// The version is that of the running agent, not the one in a saved report.
func TestHeartbeatTellsTheVersion(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	cfg.Version = "0.2.0"
	c.start(cfg)
	eventually(t, "the version", func() bool {
		st, err := c.core.Status(t.Context())
		must(t, err)
		return len(st.Nodes) == 1 && st.Nodes[0].Info.Version == "0.2.0"
	})
}
