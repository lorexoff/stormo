package e2e

import (
	"crypto/sha256"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

// TestPostgresService uses the real Docker, only with STORMO_E2E_DOCKER=1.
func TestPostgresService(t *testing.T) {
	if os.Getenv("STORMO_E2E_DOCKER") != "1" {
		// Printed, not logged: it shows also without -v.
		fmt.Println("e2e: the Docker test was NOT RUN; set STORMO_E2E_DOCKER=1 to run it")
		return
	}
	postgresService(t)
}

func postgresService(t *testing.T) {
	bin, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	// HOME is a temporary folder, so the Docker settings are named.
	config := os.Getenv("DOCKER_CONFIG")
	if config == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		config = filepath.Join(home, ".docker")
	}
	env := []string{"DOCKER_CONFIG=" + config}
	for _, name := range []string{"DOCKER_HOST", "DOCKER_CONTEXT"} {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(bin, args...).Output()
		if err != nil {
			t.Fatalf("docker %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}

	// The volume of another project, which no job may touch.
	foreign := fmt.Sprintf("stormo-e2e-foreign-%d", os.Getpid())
	docker("volume", "create", "--label", "com.docker.compose.project=e2e-other", foreign)
	t.Cleanup(func() { docker("volume", "rm", foreign) })

	c := newCluster(t, options{
		path:  filepath.Dir(bin) + ":/usr/bin:/bin:/usr/sbin:/sbin",
		env:   env,
		fakes: map[string]string{"xcrun": fakeXcrun},
	}, "n1")

	p, id := c.submit("db")
	c.awaitRuns("db", 1, 5*time.Minute) // the image may have to be pulled
	b, err := os.ReadFile(filepath.Join(c.jobs, "db"))
	c.must(err)
	database, err := url.Parse(strings.Fields(string(b))[1])
	c.must(err)
	conn, err := net.DialTimeout("tcp", database.Host, 5*time.Second)
	c.must(err)
	c.must(conn.Close())
	work, err := filepath.EvalSymlinks(filepath.Join(c.home("n1"), "agent", "work"))
	c.must(err)
	project := fmt.Sprintf("stormo-%.6x-%s", sha256.Sum256([]byte(c.read(filepath.Join(work, ".owner"))+work)), id)
	label := "label=com.docker.compose.project=" + project
	if got := docker("volume", "ls", "-q", "--filter", label); got != project+"_pgdata" {
		t.Fatalf("volumes of the job while it runs: %q", got)
	}
	c.release()
	if code := p.code(t, 3*time.Minute); code != model.ExitOK {
		t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
	}
	if got := docker("volume", "ls", "-q", "--filter", label); got != "" {
		t.Fatalf("volumes left by the job: %q", got)
	}
	if got := docker("ps", "-aq", "--filter", label); got != "" {
		t.Fatalf("containers left by the job: %q", got)
	}

	// A fixed name, here the one of the other project's volume, is refused.
	services := filepath.Join(c.project, "stormo.services.yml")
	text, err := os.ReadFile(services)
	c.must(err)
	c.must(os.WriteFile(services, []byte(strings.Replace(string(text), "pgdata: {}", "pgdata: {name: "+foreign+"}", 1)), 0o600))
	code, stdout, stderr := c.cli("run", "db")
	if code != model.ExitConfig || !strings.Contains(stdout, "which others can use too") {
		t.Fatalf("exit %d\n%s%s", code, stdout, stderr)
	}
	if got := docker("volume", "ls", "-q", "--filter", "name="+foreign); got != foreign {
		t.Fatalf("the volume of the other project: %q", got)
	}
}
