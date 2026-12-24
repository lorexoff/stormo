package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/snapshot"
)

// projectOf is the Compose project of a job of the agent that works in root. If root
// has no owner yet, it gets one.
func projectOf(t *testing.T, root, job string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(root)
	must(t, err)
	file := filepath.Join(root, ".owner")
	if !exists(file) {
		must(t, os.WriteFile(file, []byte(hash(rand.Text())[:32]+"\n"), 0o600))
	}
	id, err := os.ReadFile(file)
	must(t, err)
	return "stormo-" + hash(string(id) + real)[:12] + "-" + job
}

// Compose names a project after its folder, so the user can have one called
// stormo-7, and another agent of this computer has its own. An agent leaves
// them alone when it starts, before a job and after it.
func TestProjectsOfOthersStay(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	cfg.Detect = func(context.Context) model.NodeInfo {
		i := healthy()
		i.Tools["docker"], i.DockerRunning = "29", true
		return i
	}
	must(t, os.MkdirAll(cfg.WorkRoot, 0o700))
	left := projectOf(t, cfg.WorkRoot, "900")
	foreign := []string{"stormo-41", "stormo-7", "stormo-local-5", "stormo", projectOf(t, t.TempDir(), "7")}
	for n := range 20 { // whatever number the job gets
		foreign = append(foreign, fmt.Sprintf("stormo-%d", n))
	}
	list, err := json.Marshal(append(foreign, left))
	must(t, err)
	listed := regexp.MustCompile(`"[^"]*"`).ReplaceAllString(string(list), `{"Name":$0}`)

	dir := t.TempDir()
	script := `#!/bin/sh
echo "$*" >>'` + dir + `/commands'
case "$*" in
"compose ls "*) echo '` + listed + `' ;;
*" config "*) echo '{}' ;;
*" ps "*) echo '{"Service":"db","State":"running"}' ;;
esac
`
	must(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	c.start(cfg)

	const services = "services: {db: {image: x}}\n"
	snap, err := c.core.PutSnapshot(snapshot.Manifest{Entries: []snapshot.Entry{{Path: config.ServicesFile, Mode: 0o644, Size: int64(len(services)), SHA256: hash(services)}}})
	must(t, err)
	must(t, c.core.PutBlob(hash(services), strings.NewReader(services)))
	r, err := c.core.Submit(t.Context(), "test", api.SubmitRequest{Project: "example", Name: "test", SnapshotID: snap.ID, Fresh: true,
		Spec: config.Job{Run: "true", Weight: config.WeightLight, Needs: config.Needs{Services: []string{"db"}}}})
	must(t, err)
	if j := c.finished(r.ID); j.State != model.JobSucceeded {
		t.Fatalf("got %+v", j)
	}

	b, err := os.ReadFile(filepath.Join(dir, "commands"))
	must(t, err)
	own := projectOf(t, cfg.WorkRoot, r.ID)
	down := func(project string) string { return "compose -p " + project + " down -v --remove-orphans --timeout 5" }
	want := []string{down(left), down(own), down(own)} // at the start, before the job, after it
	var got []string
	for call := range strings.Lines(string(b)) {
		call = strings.TrimSpace(call)
		if strings.Contains(call, " down ") || strings.Contains(call, " rm ") {
			got = append(got, call)
		}
		if project, ok := strings.CutPrefix(call, "compose -p "); ok && !strings.HasPrefix(project, own+" ") && !strings.HasPrefix(project, left+" ") {
			t.Errorf("docker was asked about a project of others: %s", call)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("removals\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A job whose services start during a prune is unknown to it, and would lose
// them.
func TestServicesWaitForThePrune(t *testing.T) {
	dir := t.TempDir()
	// It lists the project of the job, holds the first prune until the file go
	// exists and notes every command.
	script := `#!/bin/sh
echo "$*" >>` + dir + `/commands
case "$*" in
*" ls "*) touch ` + dir + `/pruning; while [ ! -e ` + dir + `/go ]; do sleep 0.02; done; echo '[]' ;;
*) exit 1 ;;
esac
`
	must(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	c := newCoordinator(t)
	cfg := c.config()
	cfg.Detect = func(context.Context) model.NodeInfo {
		i := healthy()
		i.Tools["docker"], i.DockerRunning = "29", true
		return i
	}
	c.start(cfg)
	eventually(t, "the prune", func() bool { return exists(filepath.Join(dir, "pruning")) })
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Run: "true", Needs: config.Needs{Services: []string{"db"}}})
	eventually(t, "the job", func() bool { return len(c.got("/snapshots/")) > 0 })
	n := len(c.beats())
	eventually(t, "heartbeats during the prune", func() bool { return len(c.beats()) > n+20 })
	b, _ := os.ReadFile(filepath.Join(dir, "commands"))
	if strings.Count(string(b), "\n") != 1 {
		t.Fatalf("docker was used during the prune:\n%s", b)
	}
	must(t, os.WriteFile(filepath.Join(dir, "go"), nil, 0o600))
	eventually(t, "the start of the services", func() bool {
		v := c.job(id)
		return len(v.Attempts) > 0 && v.Attempts[0].Cause == model.CauseServices
	})
	b, _ = os.ReadFile(filepath.Join(dir, "commands"))
	if !strings.Contains(string(b), "-p "+projectOf(t, cfg.WorkRoot, id)+" ") {
		t.Fatalf("the services never started:\n%s", b)
	}
}

// The prune at start finds nothing. Ten minutes later the services of a job that
// is still running are there, with those of one that is gone.
func TestPruneSparesRunningJobs(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(t.TempDir(), "work")
	must(t, os.Mkdir(work, 0o700))
	running, gone := projectOf(t, work, "7"), projectOf(t, work, "8")
	script := `#!/bin/sh
echo "$*" >>` + dir + `/commands
case "$*" in
*" ls "*)
	if [ -e ` + dir + `/again ]; then echo '[{"Name":"` + running + `"},{"Name":"` + gone + `"}]'; else echo '[]'; fi
	touch ` + dir + `/again ;;
esac
`
	must(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	assigned := false // one request for work at a time
	inFakeTime(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/poll") && !assigned:
			assigned = true
			_ = json.NewEncoder(w).Encode(api.Assignment{Lease: testLease, Job: model.Job{ID: "7", Project: "example", Submitter: "test"}})
		case strings.Contains(r.URL.Path, "/snapshots/"):
			// So slow that the job is running all the time, without a process.
			for r.Context().Err() == nil {
				_, _ = io.WriteString(w, " ")
				_ = http.NewResponseController(w).Flush()
				_ = sleep(r.Context(), 20*time.Second)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}, func(cfg *Config) {
		cfg.WorkRoot = work
		cfg.Detect = func(context.Context) model.NodeInfo {
			i := healthy()
			i.Tools["docker"], i.DockerRunning = "29", true
			return i
		}
	}, func(t *testing.T, a *agent) {
		commands := func() string {
			b, _ := os.ReadFile(filepath.Join(dir, "commands"))
			return string(b)
		}
		time.Sleep(9 * time.Minute)
		if got := commands(); strings.Count(got, "\n") != 1 || !strings.Contains(got, " ls ") {
			t.Fatalf("at start: %q", got)
		}
		time.Sleep(2 * time.Minute)
		got := commands()
		if strings.Count(got, " ls ") != 2 || !strings.Contains(got, "-p "+gone+" down") {
			t.Errorf("after 10 minutes: %q", got)
		}
		if strings.Contains(got, running) {
			t.Errorf("the services of a running job were removed: %q", got)
		}
		if left := attemptsIn(t, a.cfg.SpoolDir); len(left) != 1 {
			t.Errorf("the job was not running: %v", left)
		}
	})
}

func TestNoPruneWithoutDocker(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\ntouch "+dir+"/called\n"), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := newCoordinator(t)
	c.start(c.config())
	eventually(t, "heartbeats", func() bool { return len(c.beats()) > 20 })
	if exists(filepath.Join(dir, "called")) {
		t.Fatal("docker was called although it does not run")
	}
}
