package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/snapshot"
)

func TestHeartbeatDuringSlowUpload(t *testing.T) {
	c := newCoordinator(t)
	var once sync.Once
	blocked := make(chan struct{})
	c.hook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/artifacts/") {
			once.Do(func() {
				close(blocked)
				time.Sleep(2 * time.Second)
			})
		}
		return false
	})
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Run: "echo x >out", Artifacts: []string{"out"}})
	<-blocked
	before := len(c.beats())
	time.Sleep(time.Second)
	if n := len(c.beats()) - before; n < 20 {
		t.Fatalf("%d heartbeats in 1 s", n)
	}
	if j := c.finished(id); j.State != model.JobSucceeded {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
}

func TestOddArtifactName(t *testing.T) {
	c := newCoordinator(t)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	const name = "100% done?.txt#1"
	id := c.submit(config.Job{Run: "mkdir 'a b'; echo x >'a b/" + name + "'", Artifacts: []string{"a b/*"}})
	if j := c.finished(id); j.State != model.JobSucceeded {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
	if got := c.file(id, "artifacts", "a b", name); got != "x\n" {
		t.Fatalf("got %q", got)
	}
}

// runWithArtifacts runs a job that leaves the artifacts bad and good, with
// answers to their uploads.
func runWithArtifacts(t *testing.T, end string, upload func(w http.ResponseWriter, r *http.Request) bool) (*coordinator, api.JobView) {
	t.Helper()
	c := newCoordinator(t)
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		return strings.Contains(r.URL.Path, "/artifacts/") && upload(w, r)
	})
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Run: "mkdir out; echo x >out/bad; echo x >out/good;" + end, Artifacts: []string{"out/*"}})
	eventually(t, "the end of the attempt", func() bool {
		v := c.job(id)
		return len(v.Attempts) > 0 && v.Attempts[0].State == model.AttemptDone
	})
	return c, c.job(id)
}

func TestRejectedArtifactFailsTheJob(t *testing.T) {
	refuseBad := func(status int) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/bad") {
				return false
			}
			answer(w, status, model.ExitConfig)
			return true
		}
	}
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		c, v := runWithArtifacts(t, "", refuseBad(status))
		if o := v.Job.Outcome; v.Job.State != model.JobFailed || o.Cause != model.CauseArtifacts || o.ExitCode != model.ExitJobFailed ||
			!strings.Contains(o.Reason, "out/bad") || strings.Contains(o.Reason, "out/good") || !strings.Contains(o.Summary, "out/bad") {
			t.Fatalf("%d: %s %+v", status, v.Job.State, o)
		}
		if got := c.file(v.Job.ID, "artifacts", "out", "good"); got != "x\n" {
			t.Fatalf("the other artifact: %q", got)
		}
		if n := len(c.got("/bad")); n != 1 {
			t.Fatalf("%d uploads of a refused artifact", n)
		}
	}
	// Also a job turned into a failure says what its tests did.
	c := newCoordinator(t)
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		return strings.Contains(r.URL.Path, "/artifacts/") && refuseBad(http.StatusBadRequest)(w, r)
	})
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Artifacts: []string{"bad"}, Suite: &config.Suite{Type: config.SuiteJUnit, Reports: []string{"r.xml"},
		Run: `echo x >bad; echo '<testsuite><testcase name="n"/></testsuite>' >r.xml`}})
	eventually(t, "the end of the job", func() bool { return c.job(id).Job.State.Final() })
	if o := c.job(id).Job.Outcome; o.Cause != model.CauseArtifacts || o.Tests == nil || o.Tests.Executed != 1 {
		t.Fatalf("%+v", o)
	}

	_, v := runWithArtifacts(t, "exit 1", refuseBad(http.StatusRequestEntityTooLarge))
	if o := v.Job.Outcome; o.Cause != model.CauseCommand {
		t.Fatalf("a failed job lost its cause: %+v", o)
	}
}

// The reports of failed tests are what the user needs most: if they are missing,
// the result says so.
func TestFailedJobNamesWhatIsMissing(t *testing.T) {
	refuse := func(part string, status int) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.Contains(r.URL.Path, part) {
				return false
			}
			answer(w, status, model.ExitConfig)
			return true
		}
	}
	keep := func(name string, err error) func(*agent) {
		return func(a *agent) {
			a.keepFile = func(ctx context.Context, root *os.Root, n, target string) error {
				if n == name {
					return err
				}
				return keepFile(ctx, root, n, target)
			}
		}
	}
	for name, test := range map[string]struct {
		run    string
		hook   func(http.ResponseWriter, *http.Request) bool
		change func(*agent)
		names  []string // in the summary
		absent string   // not in it
	}{
		"artifact 413": {hook: refuse("/bad", 413), names: []string{"out/bad: as the test wants"}, absent: "out/good"},
		"artifact 507": {hook: refuse("/bad", 507), names: []string{"out/bad", "out/good", "disk is full"}},
		"log 413":      {hook: refuse("/log", 413), names: []string{"log: as the test wants"}, absent: "out/"},
		"log 507":      {hook: refuse("/log", 507), names: []string{"log", "out/bad", "out/good", "disk is full"}},
		"pipe":         {run: "mkfifo out/pipe;", names: []string{"out/pipe: not a regular file"}, absent: "out/good"},
		"failed copy":  {change: keep("out/bad", errors.New("input/output error")), names: []string{"out/bad: input/output error"}, absent: "out/good"},
		"node full":    {change: keep("out/bad", syscall.ENOSPC), names: []string{"out/bad", "out/good", "no space left"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCoordinator(t)
			c.hook(test.hook)
			var log lockedBuffer
			cfg := c.config()
			cfg.Log = newTextLog(&log)
			if test.change == nil {
				test.change = func(*agent) {}
			}
			c.startWith(cfg, test.change)
			eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
			id := c.submit(config.Job{Run: "mkdir out; echo x >out/bad; echo x >out/good;" + test.run + "exit 1", Artifacts: []string{"out/*"}})
			o := c.ended(id)
			if o.Cause != model.CauseCommand || c.job(id).Job.State != model.JobFailed || o.Reason != "run exited with code 1" ||
				!strings.HasPrefix(o.Summary, "run exited with code 1\nnot delivered: ") {
				t.Fatalf("got %s %+v", c.job(id).Job.State, o)
			}
			for _, name := range test.names {
				if !strings.Contains(o.Summary, name) {
					t.Errorf("%q is not in %q", name, o.Summary)
				}
				warned(t, &log, name)
			}
			if test.absent != "" && strings.Contains(o.Summary, test.absent) {
				t.Errorf("%q is in %q", test.absent, o.Summary)
			}
			checkNoLease(t, c.job(id).Attempts[0].Lease, o, &log)
		})
	}
}

// Copying a large artifact ends with the lease or the agent.
func TestCopyStops(t *testing.T) {
	for _, test := range []struct {
		end    string
		cancel bool
		cause  model.Cause
	}{
		{"true", true, model.CauseNone},
		{"true", false, model.CauseAgentStopped},
		{"exit 1", false, model.CauseCommand},
	} {
		c := newCoordinator(t)
		cfg := c.config()
		copying := make(chan struct{})
		stop := c.startWith(cfg, func(a *agent) {
			a.keepFile = func(ctx context.Context, root *os.Root, name, target string) error {
				if name == "out/a" {
					return keepFile(ctx, root, name, target)
				}
				if name != "out/b" {
					t.Errorf("%s was copied after the end", name)
				}
				in, err := root.Open(name)
				must(t, err)
				defer in.Close()
				close(copying)
				return copyAll(ctx, io.Discard, endless{in})
			}
		})
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		id := c.submit(config.Job{Run: "mkdir out; for f in a b c; do echo x >out/$f; done;" + test.end, Artifacts: []string{"out/a", "out/b", "out/c"}})
		<-copying
		if test.cancel {
			must(t, c.core.Cancel(t.Context(), id))
			eventually(t, "an empty spool", func() bool { return len(attemptsIn(t, cfg.SpoolDir)) == 0 })
			if n := len(c.got("/complete")); n != 0 {
				t.Fatalf("%d results of a lost lease", n)
			}
			continue
		}
		stop()
		o := c.ended(id)
		if o.Cause != test.cause {
			t.Fatalf("%s: got %+v", test.end, o)
		}
		if test.cause == model.CauseCommand && (!strings.Contains(o.Summary, "out/b") || !strings.Contains(o.Summary, "out/c") || strings.Contains(o.Summary, "out/a") ||
			!strings.Contains(o.Summary, "the agent stopped")) {
			t.Fatalf("summary %q", o.Summary)
		}
	}
}

// endless is a file that never ends.
type endless struct{ io.Reader }

func (e endless) Read(p []byte) (int, error) {
	_, _ = e.Reader.Read(p[:min(len(p), 1)])
	return len(p), nil
}

// A cut body also gives a 400, but says nothing about the artifact.
func TestCutUploadIsRepeated(t *testing.T) {
	var once sync.Once
	c, v := runWithArtifacts(t, "", func(w http.ResponseWriter, _ *http.Request) (cut bool) {
		once.Do(func() { answer(w, http.StatusBadRequest, model.ExitInfra); cut = true })
		return cut
	})
	if v.Job.State != model.JobSucceeded || len(c.got("/artifacts/")) != 3 {
		t.Fatalf("%s %+v after %d uploads", v.Job.State, v.Job.Outcome, len(c.got("/artifacts/")))
	}
}

func TestCoordinatorDiskFull(t *testing.T) {
	full := func(w http.ResponseWriter, _ *http.Request) bool {
		answer(w, http.StatusInsufficientStorage, model.ExitInfra)
		return true
	}
	_, v := runWithArtifacts(t, "", full)
	if v.Attempts[0].Cause != model.CauseCoordinator || v.Job.State != model.JobQueued {
		t.Fatalf("%s, attempts %+v", v.Job.State, v.Attempts)
	}
	_, v = runWithArtifacts(t, "exit 1", full)
	if v.Attempts[0].Cause != model.CauseCommand || v.Job.State != model.JobFailed {
		t.Fatalf("a failed job lost its cause: %s, attempts %+v", v.Job.State, v.Attempts)
	}
}

// The artifacts are asked for: without them it is no success. But the result says
// what happened, and is delivered at the first try.
func TestCoordinatorDiskFullIsInTheResult(t *testing.T) {
	c := newCoordinator(t)
	c.refuse("/artifacts/", http.StatusInsufficientStorage, model.ExitInfra)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Retry: config.RetryNever, Artifacts: []string{"out"}, Suite: &config.Suite{Type: config.SuiteJUnit, Reports: []string{"r.xml"},
		Run: `echo x >out; echo '<testsuite><testcase name="n"/></testsuite>' >r.xml`}})
	j := c.finished(id)
	if o := j.Outcome; j.State != model.JobInfraFailed || o.Cause != model.CauseCoordinator || o.ExitCode != model.ExitInfra ||
		!strings.Contains(o.Reason, "out: the coordinator's disk is full") || o.Tests == nil || o.Tests.Executed != 1 || o.Tests.Failed != 0 {
		t.Errorf("%s %+v", j.State, o)
	}
	if n := len(c.got("/artifacts/")); n != 1 {
		t.Errorf("%d uploads", n)
	}
	if n := len(c.got("/complete")); n != 1 {
		t.Errorf("%d deliveries", n)
	}
}

func TestRefusedLog(t *testing.T) {
	for _, test := range []struct {
		status int
		run    string
		want   model.Cause
	}{
		{http.StatusInsufficientStorage, "echo x", model.CauseCoordinator},
		{http.StatusInsufficientStorage, "exit 1", model.CauseCommand},
		{http.StatusRequestEntityTooLarge, "echo x", model.CauseNone},
	} {
		c := newCoordinator(t)
		c.refuse("/log", test.status, model.ExitInfra)
		c.start(c.config())
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		id := c.submit(config.Job{Run: test.run})
		eventually(t, "the end of the attempt", func() bool {
			v := c.job(id)
			return len(v.Attempts) > 0 && v.Attempts[0].State == model.AttemptDone
		})
		if got := c.job(id).Attempts[0].Cause; got != test.want {
			t.Fatalf("%d, %s: cause %q, want %q", test.status, test.run, got, test.want)
		}
		// A success says so too, where the user reads it.
		if o := c.ended(id); !strings.Contains(o.Summary, "not delivered: the rest of the log") || o.Success != (test.want == model.CauseNone) {
			t.Errorf("%d, %s: got %+v", test.status, test.run, o)
		}
	}
}

// Links that leave the workspace, folders and pipes are not artifacts. A pipe
// would block whoever opens it.
func TestArtifactsMustBeFilesOfTheWorkspace(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	must(t, os.WriteFile(secret, []byte("private"), 0o600))
	c := newCoordinator(t)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Artifacts: []string{"out/*"},
		Run: "mkdir out dir; echo x >out/good; ln -s " + secret + " out/leak; ln -s ../dir out/folder; mkfifo out/pipe; ln -s good out/link"})
	j := c.finished(id)
	if j.Outcome.Cause != model.CauseArtifacts {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
	for _, name := range []string{"out/leak", "out/folder", "out/pipe"} {
		if !strings.Contains(j.Outcome.Reason, name) {
			t.Errorf("%s not named in %q", name, j.Outcome.Reason)
		}
	}
	for _, name := range []string{"good", "link"} {
		if got := c.file(id, "artifacts", "out", name); got != "x\n" {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := c.got("/leak"); len(got) != 0 {
		t.Error("a file outside the workspace was sent")
	}
}

// A coordinator that is away while the code is copied costs no attempt.
func TestDownloadsAreRepeated(t *testing.T) {
	c := newCoordinator(t)
	failed := map[string]bool{}
	var mu sync.Mutex
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, part := range []string{"/snapshots/", "/blobs"} {
			if strings.Contains(r.URL.Path, part) && !failed[part] {
				failed[part] = true
				if part == "/snapshots/" {
					answer(w, http.StatusServiceUnavailable, model.ExitInfra)
					return true
				}
				w.Header().Set("Content-Length", "5") // and breaks off
				_, _ = io.WriteString(w, "he")
				_ = http.NewResponseController(w).Flush()
				panic(http.ErrAbortHandler)
			}
		}
		return false
	})
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Run: `test "$(cat a.txt)" = hello`})
	if j := c.finished(id); j.State != model.JobSucceeded || len(c.job(id).Attempts) != 1 {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
}

// The copy goes on from the files that arrived, never from the beginning, and an
// altered one is dropped and asked for again.
func TestDownloadGoesOnFromWhatArrived(t *testing.T) {
	c := newCoordinator(t)
	big := strings.Repeat("0123456789abcdef", 1<<14) + "end"
	contents := map[string]string{"a": "first", "b": "second", "c": big, "d": "last"}
	var m snapshot.Manifest
	for _, name := range slices.Sorted(maps.Keys(contents)) {
		m.Entries = append(m.Entries, snapshot.Entry{Path: name, Mode: 0o644, Size: int64(len(contents[name])), SHA256: hash(contents[name])})
	}
	snap, err := c.core.PutSnapshot(m)
	must(t, err)
	for _, text := range contents {
		must(t, c.core.PutBlob(hash(text), strings.NewReader(text)))
	}
	// send writes a stream of texts, each under the hash of the one it stands for.
	send := func(w io.Writer, texts, as []string) {
		out := api.NewContentWriter(w)
		for i, text := range texts {
			must(t, out.Add(hash(as[i]), int64(len(text)), strings.NewReader(text)))
		}
		must(t, out.Close())
	}
	tries := 0
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/agent/blobs") {
			return false
		}
		switch tries++; tries {
		case 1: // breaks in the middle of the third file
			var b bytes.Buffer
			noise := make([]byte, 300<<10)
			_, _ = rand.Read(noise)
			send(&b, []string{"first", "second", string(noise)}, []string{"first", "second", big})
			_, _ = w.Write(b.Bytes()[:b.Len()/2])
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		case 2: // the third file is altered
			send(w, []string{strings.Replace(big, "end", "END", 1), "last"}, []string{big, "last"})
			return true
		case 3: // ends early, as a full stream does
			send(w, []string{big}, []string{big})
			return true
		}
		return false
	})
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	r, err := c.core.Submit(t.Context(), "test", api.SubmitRequest{Project: "example", Name: "test", SnapshotID: snap.ID, Fresh: true,
		Spec: config.Job{Run: `test "$(cat a b d)" = firstsecondlast && test "$(tail -c 3 c)" = end`, Weight: config.WeightLight}})
	must(t, err)
	if j := c.finished(r.ID); j.State != model.JobSucceeded || len(c.job(r.ID).Attempts) != 1 {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
	all := []string{hash("first"), hash("second"), hash(big), hash("last")}
	want := [][]string{all, all[2:], all[2:], all[3:]}
	var asked [][]string
	for _, s := range c.got("/agent/blobs") {
		var req api.ContentsRequest
		must(t, json.Unmarshal(s.body, &req))
		asked = append(asked, req.SHA256)
	}
	if !reflect.DeepEqual(asked, want) {
		t.Fatalf("asked for %v, want %v", asked, want)
	}
}

// Two names that the disk of the node takes for the same: a fault of the project,
// told once, and not one of the node to try again.
func TestNamesTheDiskFoldsEndTheJob(t *testing.T) {
	probe := t.TempDir()
	must(t, os.WriteFile(filepath.Join(probe, "\u00e9"), nil, 0o600))
	if !exists(filepath.Join(probe, "e\u0301")) {
		return // this disk tells them apart
	}
	c := newCoordinator(t)
	var m snapshot.Manifest
	for _, name := range []string{"cafe\u0301", "caf\u00e9"} {
		m.Entries = append(m.Entries, snapshot.Entry{Path: name, Mode: 0o644, Size: int64(len(name)), SHA256: hash(name)})
		must(t, c.core.PutBlob(hash(name), strings.NewReader(name)))
	}
	snap, err := c.core.PutSnapshot(m)
	must(t, err)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	r, err := c.core.Submit(t.Context(), "test", api.SubmitRequest{Project: "example", Name: "test", SnapshotID: snap.ID, Fresh: true,
		Spec: config.Job{Run: "true", Weight: config.WeightLight}})
	must(t, err)
	if j := c.finished(r.ID); j.Outcome.Cause != model.CauseConfig || !strings.Contains(j.Outcome.Reason, "for the same name") || len(c.job(r.ID).Attempts) != 1 {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
}

func TestMissingSnapshotIsNotRepeated(t *testing.T) {
	c := newCoordinator(t)
	c.refuse("/snapshots/", http.StatusNotFound, model.ExitConfig)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Run: "true"})
	eventually(t, "the end of the attempt", func() bool {
		v := c.job(id)
		return len(v.Attempts) > 0 && v.Attempts[0].Cause == model.CauseSync
	})
	if n := len(c.got("/snapshots/")); n != 1 {
		t.Fatalf("%d requests", n)
	}
}

// Everything the agent logs, also on errors, is free of tokens, secrets, job
// variables and leases.
func TestNothingPrivateIsLogged(t *testing.T) {
	withFakeTime(t, nothingPrivateIsLogged)
}

func nothingPrivateIsLogged(t *testing.T, c *coordinator) {
	var out lockedBuffer
	cfg := c.config()
	cfg.Log = newTextLog(&out)
	secret(t, cfg, "example", "KEY=s3cr3t-value\n")
	c.refuse("/complete", http.StatusServiceUnavailable, model.ExitInfra)
	stop := c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Run: `echo "$KEY $VAR"`, Env: map[string]string{"VAR": "variable-value"}, Secrets: []string{"KEY"}})
	eventually(t, "a failed delivery", func() bool { return len(c.got("/complete")) > 0 })
	c.hook(func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) })
	eventually(t, "a logged network error", func() bool { return strings.Contains(out.String(), "EOF") })
	eventually(t, "a repeated delivery", func() bool { return len(c.got("/complete")) > 1 })
	stop()
	for _, private := range []string{c.token, "s3cr3t-value", "variable-value", c.job(id).Attempts[0].Lease} {
		if strings.Contains(out.String(), private) || strings.Contains(out.String(), url.PathEscape(private)) {
			t.Errorf("%q is in the log:\n%s", private, out.String())
		}
	}
}

func TestPathlessChecksEveryError(t *testing.T) {
	open := &os.PathError{Op: "open", Path: "out/app", Err: syscall.EACCES}
	read := &os.PathError{Op: "read", Path: "out/app", Err: syscall.EIO}
	sync := &os.PathError{Op: "sync", Path: "/spool/" + testLease + "/artifact-0", Err: syscall.ENOSPC}
	rename := &os.LinkError{Op: "rename", Old: "/spool/" + testLease + "/.tmp-1", New: "/spool/x", Err: syscall.EIO}
	for _, test := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{open, "open out/app: permission denied"},
		{fmt.Errorf("copy: %w", open), "copy: open out/app: permission denied"},
		{sync, "sync: no space left on device"},
		{localError{sync}, "sync: no space left on device"},
		{errors.Join(read, sync), "read out/app: input/output error\nsync: no space left on device"},
		{errors.Join(sync, nil, rename), "sync: no space left on device\nrename: input/output error"},
		{fmt.Errorf("keep: %w", errors.Join(read, errors.Join(open, sync))), "read out/app: input/output error\nopen out/app: permission denied\nsync: no space left on device"},
	} {
		got := ""
		if err := pathless(test.err); err != nil {
			got = err.Error()
		}
		if got != test.want {
			t.Errorf("%v: got %q, want %q", test.err, got, test.want)
		}
	}
	// One line in a summary, and still a full disk for who looks for one.
	if got := missed("out/app", errors.Join(read, sync)); got != "out/app: read out/app: input/output error; sync: no space left on device" {
		t.Errorf("got %q", got)
	}
	if !diskFull(pathless(errors.Join(read, sync))) {
		t.Error("the cause was lost")
	}
}

// Another program can answer on the coordinator's address while that is down.
func TestAnswersOfAnotherServerCountForNothing(t *testing.T) {
	for _, part := range []string{"/confirm", "/log", "/complete"} {
		for _, status := range []int{http.StatusOK, http.StatusConflict} {
			t.Run(fmt.Sprintf("%s %d", part[1:], status), func(t *testing.T) {
				withFakeTime(t, func(t *testing.T, c *coordinator) {
					var log lockedBuffer
					cfg := c.config()
					cfg.HeartbeatEvery, cfg.Log = model.HeartbeatEvery, newTextLog(&log)
					c.start(cfg)
					time.Sleep(time.Second)
					back := time.Now().Add(10 * time.Second)
					var foreign atomic.Int32
					c.hook(func(w http.ResponseWriter, r *http.Request) bool {
						if !strings.HasSuffix(r.URL.Path, part) || time.Now().After(back) {
							return false
						}
						foreign.Add(1)
						w.Header().Del(api.HeaderProtocol)
						w.WriteHeader(status)
						_, _ = io.WriteString(w, "<html>It works!</html>")
						return true
					})
					ran := filepath.Join(t.TempDir(), "ran")
					id := c.submit(config.Job{Run: "echo result; echo run >>" + ran})
					time.Sleep(time.Minute)
					if v := c.job(id); v.Job.State != model.JobSucceeded || len(v.Attempts) != 1 {
						t.Fatalf("got %s, attempts %+v", v.Job.State, v.Attempts)
					}
					if b, _ := os.ReadFile(ran); string(b) != "run\n" {
						t.Errorf("the command left %q", b)
					}
					if got := c.file(id, "log"); !strings.Contains(got, "result") {
						t.Errorf("log %q", got)
					}
					if left := attemptsIn(t, cfg.SpoolDir); len(left) != 0 {
						t.Errorf("spool %v", left)
					}
					if n := foreign.Load(); n < 2 || n > 5 { // 0, 1, 3 and 7 s
						t.Errorf("%d answers of another server", n)
					}
					warned(t, &log, "not a stormo coordinator")
				})
			})
		}
	}
}

// A job can put a pipe in the place of its own folder: to open it would wait.
func TestDeliveryFromAPipe(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "src")
	must(t, syscall.Mkfifo(pipe, 0o600))
	done := make(chan error, 1)
	go func() { done <- (&agent{}).keepArtifacts(context.Background(), &attempt{}, pipe, nil) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a pipe was taken for a folder")
		}
	case <-time.After(20 * time.Second):
		t.Error("it waits")
	}
}

// A job can put pipes where the agent reads and writes: the place comes back.
func TestAPipeInTheSpoolIsNotWaitedFor(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	cfg.MaxJobs = 1
	stop := c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	evil := "for d in '" + cfg.SpoolDir + "'/*/; do rm -f \"$d/log\"; mkfifo \"$d/log\" \"$d/artifact-0\"; done; echo x >out"
	j := c.finished(c.submit(config.Job{Run: evil, Artifacts: []string{"out"}}))
	if !strings.Contains(j.Outcome.Summary+j.Outcome.Reason, "not a regular file") {
		t.Errorf("got %s %+v", j.State, j.Outcome)
	}
	if j := c.finished(c.submit(config.Job{Run: "true"})); j.State != model.JobSucceeded {
		t.Fatalf("the next job: %s %+v", j.State, j.Outcome)
	}
	stop()

	// And those a start reads.
	left := filepath.Join(cfg.SpoolDir, strings.Repeat("a", 32))
	must(t, os.MkdirAll(left, 0o700))
	must(t, os.RemoveAll(infoFile(cfg.SpoolDir)))
	must(t, syscall.Mkfifo(filepath.Join(left, "attempt.json"), 0o600))
	must(t, syscall.Mkfifo(infoFile(cfg.SpoolDir), 0o600))
	before := len(c.beats())
	c.start(cfg)
	eventually(t, "the node again", func() bool { return len(c.beats()) > before })

	secrets := filepath.Join(t.TempDir(), "web.env")
	must(t, syscall.Mkfifo(secrets, 0o600))
	if _, err := LoadSecrets(secrets); err == nil {
		t.Error("read the secrets from a pipe")
	}
}
