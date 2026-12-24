package cli

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// The tools of agents kill a command that goes on after its limit: the result has
// to come before, also when its files are slow. The next try goes on from the
// files that have arrived.
func TestDownloadEndsWithTheWaitLimit(t *testing.T) {
	l := newLocal(t)
	var slow atomic.Bool
	slow.Store(true)
	var logs, first atomic.Int32
	srv := fake(t, func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set(api.HeaderLease, "a")
		switch r.URL.Path {
		case "/v1/jobs/7":
			_ = json.NewEncoder(rw).Encode(api.JobView{Job: model.Job{ID: "7", Name: "test", State: model.JobSucceeded}})
		case "/v1/jobs/7/log":
			const log = "the log\n"
			if r.URL.Query().Get("from") == "7" {
				_, _ = io.WriteString(rw, log[7:])
				return
			}
			logs.Add(1)
			_, _ = io.WriteString(rw, log)
		case "/v1/jobs/7/artifacts":
			_, _ = io.WriteString(rw, `["a.txt","dir/b.txt","c.txt"]`)
		case "/v1/jobs/7/artifacts/a.txt":
			first.Add(1)
			_, _ = io.WriteString(rw, "a")
		default:
			_, _ = io.WriteString(rw, "ha")
			if slow.Load() {
				_ = http.NewResponseController(rw).Flush()
				<-r.Context().Done()
				return
			}
			_, _ = io.WriteString(rw, "lf")
		}
	})
	l.configure(srv.URL, "")
	l.app.grace = 300 * time.Millisecond
	for _, args := range [][]string{{"wait", "7", "--wait-limit", "50ms"}, {"results", "7", "--wait-limit", "50ms"}} {
		start := time.Now()
		l.want(model.ExitOK, args...)
		if d := time.Since(start); d < 250*time.Millisecond || d > 5*time.Second {
			t.Errorf("%v: after %v", args, d)
		}
		contains(t, l.out.String(), "job 7: succeeded: test\n", "incomplete: ", "dir/b.txt", "stormo results 7", "\nnext: none\n")
		if _, err := os.Stat(l.runs("7", "artifacts", "dir", "b.txt")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("half a file is taken for a whole one: %v", err)
		}
	}
	slow.Store(false)
	l.want(model.ExitOK, "results", "7")
	if strings.Contains(l.out.String(), "incomplete") || read(t, l.runs("7", "artifacts", "dir", "b.txt")) != "half" ||
		read(t, l.runs("7", "artifacts", "c.txt")) != "half" || read(t, l.runs("7", "log")) != "the log\n" {
		t.Errorf("%s", l.out)
	}
	if logs.Load() != 1 || first.Load() != 1 {
		t.Errorf("the log came %d times, a.txt %d", logs.Load(), first.Load())
	}
	if entries, _ := os.ReadDir(l.runs("7")); len(entries) != 4 { // artifacts, lock, log, saved.json
		t.Errorf("left: %v", entries)
	}
}

// The limit passes during the upload: no job exists yet, and that is said.
func TestUploadEndsWithTheWaitLimit(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	var fast atomic.Bool
	w.onUpload(func(_ int64, rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if fast.Load() {
			real.ServeHTTP(rw, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	w.app.grace = 300 * time.Millisecond
	start := time.Now()
	w.want(model.ExitRunning, "run", "lint", "--wait-limit", "50ms")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("after %v", d)
	}
	contains(t, w.errs.String(), "no job exists yet", "\nnext: stormo run lint --wait-limit 50ms\n")
	w.want(model.ExitRunning, "run", "lint", "--wait-limit", "50ms", "--json")
	var e api.Error
	if err := json.Unmarshal([]byte(w.out.String()), &e); err != nil || e.ExitCode != model.ExitRunning ||
		*e.Next != (api.Next{Kind: "wait", Command: "stormo run lint --wait-limit 50ms --json"}) {
		t.Errorf("%s", w.out)
	}
	if _, err := os.Stat(filepath.Join(w.app.Home, "runs")); err == nil || w.count("POST /v1/jobs") != 0 {
		t.Error("a job was started")
	}
	fast.Store(true)
	w.want(model.ExitOK, "run", "lint")
}

// 0 would keep every heavy job away for ever, while elsewhere it
// means no limit.
func TestMaxLoadIsNotZero(t *testing.T) {
	l := newLocal(t)
	for _, zero := range []string{"0", "0.0", "-0"} {
		l.want(model.ExitConfig, "agent", "--max-load", zero)
		contains(t, l.errs.String(), "max-load", "for no limit: --max-load 1000")
	}
	l.want(model.ExitConfig, "agent", "--max-load", "0.1", "--min-free-disk", "0", "--min-free-memory", "0")
	contains(t, l.errs.String(), "not a node yet")
}

func TestAgentOnlyForSomeAccesses(t *testing.T) {
	l := newLocal(t)
	for _, wrong := range []string{"", "ana,", "Ana", "ana bob"} {
		l.want(model.ExitConfig, "agent", "--only", wrong)
		contains(t, l.errs.String(), "only", "names of accesses")
	}
	// The choice is written on the computer, for every start: not among the arguments.
	for _, args := range [][]string{{"agent", "--only", "bob,ana"}, {"service", "install", "agent", "--", "--only", "bob,ana"}} {
		l.want(model.ExitConfig, args...)
		contains(t, l.errs.String(), "--only goes with --join", "stormo agent only ana,bob")
	}

	w := newWorld(t)
	token := w.enroll("n1")
	info := model.NodeInfo{OS: []string{"macos"}, Limits: model.NodeLimits{Only: []string{"ana", "bob"}}}
	if status := w.node(token, "/v1/agent/heartbeat", api.HeartbeatRequest{Info: info}, nil); status != 200 {
		t.Fatal(status)
	}
	w.as("ana.agent", "user")
	w.want(model.ExitOK, "status")
	contains(t, w.out.String(), "\n  only for ana\n  only for bob (no valid access has this name)\n")
}
