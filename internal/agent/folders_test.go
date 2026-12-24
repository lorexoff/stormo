package agent

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// The names come from the coordinator and become a path on this computer.
func TestLaneIsOfTheProjectAndThePerson(t *testing.T) {
	root := filepath.Join(t.TempDir(), "work")
	a := &agent{cfg: Config{WorkRoot: root, MaxJobs: 1}}
	lane := func(project, submitter string) (string, error) {
		ws, unlock, err := a.lane(model.Job{Project: project, Submitter: submitter})
		if err != nil {
			return "", err
		}
		unlock()
		rel, err := filepath.Rel(root, ws.Dir())
		return filepath.ToSlash(rel), err
	}
	for _, c := range [][2]string{ // project, submitter
		{"web", ""}, {"web", ".."}, {"web", "..agent"}, {"web", ".ana"}, {"web", "a/b"}, {"web", "../x"}, {"web", "ana@bob"},
		{"web", "ana@bob.agent"}, {"", "ana"}, {"..", "ana"}, {"a/b", "ana"}, {"web@bob", "local"}, {"web@bob", "ana"},
	} {
		if dir, err := lane(c[0], c[1]); err == nil {
			t.Errorf("%q of %q runs in %s", c[0], c[1], dir)
		}
	}
	if found, _ := fs.Glob(os.DirFS(filepath.Dir(root)), "*/*"); len(found) > 0 {
		t.Errorf("created %v", found)
	}
	for submitter, want := range map[string]string{
		"local": "web/lane-0/src", "local.agent": "web/lane-0/src",
		"ana": "web@ana/lane-0/src", "ana.agent": "web@ana/lane-0/src", "bob": "web@bob/lane-0/src",
	} {
		if got, err := lane("web", submitter); err != nil || got != want {
			t.Errorf("%s: %q %v, want %s", submitter, got, err, want)
		}
	}
}

// Two people on one project: neither gets what the other left, and one person
// with two accesses finds the folder ready. The coordinator takes the names of
// the folders in the heartbeat as they are, as 0.1.0 does.
func TestPeopleDoNotShareAFolder(t *testing.T) {
	c := newCoordinator(t)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	dir := t.TempDir()
	// The job says what the setup left in the cache, then spoils it.
	spec := config.Job{
		Run:       "cat cache/f >>" + dir + "/seen && echo spoiled >cache/f",
		CacheDirs: []string{"cache"}, Weight: config.WeightLight,
	}
	setup := "mkdir -p cache && echo clean >cache/f && echo x >>" + dir + "/setups"
	snap := c.job(c.submit(config.Job{Run: "true"})).Job.SnapshotID
	for _, submitter := range []string{"ana", "bob", "ana.agent", "local"} {
		r, err := c.core.Submit(t.Context(), submitter, api.SubmitRequest{Project: "web", Name: "test", SnapshotID: snap, Setup: setup, Spec: spec})
		must(t, err)
		if job := c.finished(r.ID); !job.Outcome.Success {
			t.Fatalf("%s: %+v", submitter, job.Outcome)
		}
	}
	seen, err := os.ReadFile(filepath.Join(dir, "seen"))
	must(t, err)
	if got := strings.Fields(string(seen)); !slices.Equal(got, []string{"clean", "clean", "spoiled", "clean"}) {
		t.Errorf("ana, bob, ana.agent, local found %v", got)
	}
	setups, err := os.ReadFile(filepath.Join(dir, "setups"))
	must(t, err)
	if n := len(strings.Fields(string(setups))); n != 3 {
		t.Errorf("%d setups, want one for ana, bob and local", n)
	}
	eventually(t, "the warm folders", func() bool {
		beats := c.beats()
		got := slices.Clone(beats[len(beats)-1].Projects)
		slices.Sort(got)
		return slices.Equal(got, []string{"example@test", "web", "web@ana", "web@bob"}) // submit is of the access "test"
	})
}
