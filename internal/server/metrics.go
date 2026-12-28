package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/store"
)

// Ready says whether the coordinator does its work: the database answers and the
// assignment loop goes round.
func (c *Core) Ready(ctx context.Context) bool {
	c.mu.Lock()
	ready := !c.closed && !c.passed.IsZero() && time.Since(c.passed) <= c.readyWithin
	c.mu.Unlock()
	return ready && c.store.Ping(ctx) == nil
}

// readyz says to anybody whether the coordinator is Ready, and no more.
func (h *handler) readyz(w http.ResponseWriter, r *http.Request) {
	if !h.Ready(r.Context()) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "not ready\n")
		return
	}
	_, _ = io.WriteString(w, "ready\n")
}

// measure sizes what takes long to size: it runs with the pruning, not at every
// request.
func (c *Core) measure(ctx context.Context) error {
	sizes := map[string]int64{}
	for part, dir := range map[string]string{"archive": "archive", "leases": "leases"} {
		err := filepath.WalkDir(filepath.Join(c.cfg.DataDir, dir), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				var info fs.FileInfo
				if info, err = d.Info(); err == nil {
					sizes[part] += info.Size()
				}
			}
			if errors.Is(err, fs.ErrNotExist) { // removed meanwhile
				err = nil
			}
			return errors.Join(err, ctx.Err())
		})
		if err != nil {
			return fmt.Errorf("measure %s: %w", part, err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sizes = sizes
	return nil
}

// label escapes the value of a label.
func label(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

// exposition is the text format of Prometheus.
type exposition struct{ bytes.Buffer }

func (e *exposition) family(name, kind, help string) {
	fmt.Fprintf(e, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

// value writes a series without labels.
func (e *exposition) value(series string, v float64) {
	fmt.Fprintf(e, "%s %s\n", series, strconv.FormatFloat(v, 'g', -1, 64))
}

// series is a name with its one label.
func series(name, key, value string) string {
	return fmt.Sprintf(`%s{%s="%s"}`, name, key, label(value))
}

func (e *exposition) histogram(name, help string, h store.Histogram) {
	e.family(name, "histogram", help)
	for i, le := range store.Buckets {
		n := uint64(0)
		if h.Counts != nil {
			n = h.Counts[i]
		}
		e.value(series(name+"_bucket", "le", strconv.FormatFloat(le, 'f', -1, 64)), float64(n))
	}
	e.value(series(name+"_bucket", "le", "+Inf"), float64(h.Count))
	e.value(name+"_sum", h.Sum)
	e.value(name+"_count", float64(h.Count))
}

// metrics tells numbers, and names only nodes and causes: an access of any role
// reads them, and they end up far from here. It reads the unfinished jobs and
// the nodes; the rest is counted as it happens.
func (h *handler) metrics(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	queued, running, err := h.store.Queue(r.Context())
	if err != nil {
		return err
	}
	nodes, err := h.store.Nodes(r.Context())
	if err != nil {
		return err
	}
	counted := h.store.Counters()
	var e exposition

	e.family("stormo_jobs_queued", "gauge", "Jobs waiting for a node, by what they wait for.")
	for _, class := range []model.WaitClass{model.WaitNone, model.WaitBusy, model.WaitResources, model.WaitOffline} {
		reason := string(class)
		if class == model.WaitNone {
			reason = "none"
		}
		e.value(series("stormo_jobs_queued", "reason", reason), float64(queued[class]))
	}
	e.family("stormo_jobs_running", "gauge", "Jobs running.")
	e.value("stormo_jobs_running", float64(running))
	e.family("stormo_jobs_finished_total", "counter", "Jobs that reached a final state.")
	for _, state := range []model.JobState{model.JobSucceeded, model.JobFailed, model.JobInfraFailed, model.JobCancelled, model.JobNoNode} {
		e.value(series("stormo_jobs_finished_total", "state", string(state)), float64(counted.Finished[state]))
	}
	e.histogram("stormo_job_wait_seconds", "Time from the submission of a job to its first start.", counted.Wait)
	e.histogram("stormo_job_duration_seconds", "Time from the first start of a job to its end.", counted.Duration)
	e.family("stormo_attempts_started_total", "counter", "Attempts that a node started.")
	e.value("stormo_attempts_started_total", float64(counted.Started))
	e.family("stormo_attempts_failed_total", "counter", "Attempts that did not succeed, by cause.")
	for _, cause := range store.Causes {
		e.value(series("stormo_attempts_failed_total", "cause", string(cause)), float64(counted.Failed[cause]))
	}

	states := map[string]int{}
	for _, n := range nodes {
		switch {
		case n.Drained:
			states["drained"]++
		case n.Online:
			states["online"]++
		default:
			states["offline"]++
		}
	}
	e.family("stormo_nodes", "gauge", "Registered nodes by state.")
	for _, state := range []string{"online", "offline", "drained"} {
		e.value(series("stormo_nodes", "state", state), float64(states[state]))
	}
	now := h.cfg.Now()
	e.family("stormo_node_last_heartbeat_age_seconds", "gauge", "Time since the last heartbeat of a node.")
	for _, n := range nodes {
		if !n.LastSeen.IsZero() {
			e.value(series("stormo_node_last_heartbeat_age_seconds", "node", n.ID), max(now.Sub(n.LastSeen).Seconds(), 0))
		}
	}
	e.family("stormo_node_disk_free_bytes", "gauge", "Free disk space that a node reports.")
	for _, n := range nodes {
		if !n.LastSeen.IsZero() {
			e.value(series("stormo_node_disk_free_bytes", "node", n.ID), float64(n.Info.DiskFree))
		}
	}

	h.mu.Lock()
	sizes := h.sizes // replaced as a whole, never changed
	h.mu.Unlock()
	e.family("stormo_data_bytes", "gauge", "Size of the data of the coordinator; archive and leases as of the last pruning.")
	db := filepath.Join(h.cfg.DataDir, "stormo.db")
	var size int64
	for _, path := range []string{db, db + "-wal"} {
		if info, err := os.Stat(path); err == nil {
			size += info.Size()
		}
	}
	e.value(series("stormo_data_bytes", "part", "database"), float64(size))
	for _, part := range []string{"archive", "leases"} {
		if sizes != nil {
			e.value(series("stormo_data_bytes", "part", part), float64(sizes[part]))
		}
	}
	if free, err := platform.DiskFree(h.cfg.DataDir); err == nil {
		e.family("stormo_data_free_bytes", "gauge", "Free space on the disk of the data of the coordinator.")
		e.value("stormo_data_free_bytes", float64(free))
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write(e.Bytes()) // the client is gone
	return nil
}
