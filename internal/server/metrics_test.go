package server

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// A line of the text format of Prometheus.
var promLine = regexp.MustCompile(`^(# (HELP|TYPE) [a-z_]+ .+|[a-z_]+(\{([a-z_]+="(\\[\\"n]|[^"\\])*",?)+\})? [0-9.+eInf-]+)$`)

// has reports whether a series has that value.
func has(t *testing.T, body, series string) {
	t.Helper()
	if !strings.Contains("\n"+body, "\n"+series+"\n") {
		t.Errorf("no series %q", series)
	}
}

func TestMetrics(t *testing.T) {
	e := newHTTPEnv(t, "n1", "n2")
	e.beat("n1")
	r := e.request("secretjob")
	r.Project = "secretproject"
	e.submit(r)
	e.clk.add(3 * time.Second)
	lease := e.start("n1")
	e.clk.add(20 * time.Second)
	e.must(e.c.Complete(t.Context(), "n1", lease, model.Outcome{Cause: model.CauseCommand, ExitCode: 1}))
	e.beat("n1")
	r = e.request("lost")
	e.submit(r)
	lease = e.start("n1")
	e.must(e.c.Complete(t.Context(), "n1", lease, model.Outcome{Cause: `bad" cause`, ExitCode: 2}))
	e.must(e.c.SetDrained(t.Context(), "n2", true))
	e.beatWith("n1", func(i *model.NodeInfo) { i.Load = 99 })
	e.submit(e.request("waiting"))
	e.must(e.c.Tick(t.Context())) // says why it waits
	eve := e.access("secretaccess", model.RoleViewer, 0)
	e.must(e.c.measure(t.Context()))

	// Prometheus does not send the protocol of Stormo.
	got := e.send(eve, "GET", "/metrics", nil, func(r *http.Request) { r.Header.Del(api.HeaderProtocol) })
	e.want(200, got)
	if ct := got.header.Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("content type %q", ct)
	}
	for _, line := range strings.Split(strings.TrimSuffix(got.body, "\n"), "\n") {
		if !promLine.MatchString(line) {
			t.Errorf("not a line of the format: %q", line)
		}
	}
	for _, name := range []string{"secretjob", "secretproject", "secretaccess", "bad"} {
		if strings.Contains(got.body, name) {
			t.Errorf("%q is in the metrics", name)
		}
	}
	for _, series := range []string{
		`stormo_jobs_running 0`,
		`stormo_jobs_queued{reason="resources"} 1`,
		`stormo_jobs_finished_total{state="failed"} 2`,
		`stormo_attempts_started_total 2`,
		`stormo_attempts_failed_total{cause="command"} 1`,
		`stormo_attempts_failed_total{cause="other"} 1`,
		`stormo_job_wait_seconds_bucket{le="5"} 2`,
		`stormo_job_wait_seconds_count 2`,
		`stormo_job_wait_seconds_sum 3`,
		`stormo_job_duration_seconds_bucket{le="15"} 1`,
		`stormo_job_duration_seconds_bucket{le="60"} 2`,
		`stormo_job_duration_seconds_sum 20`,
		`stormo_nodes{state="online"} 1`,
		`stormo_nodes{state="offline"} 0`,
		`stormo_nodes{state="drained"} 1`,
		`stormo_node_last_heartbeat_age_seconds{node="n1"} 0`,
		`stormo_node_disk_free_bytes{node="n1"} 1.073741824e+11`,
	} {
		has(t, got.body, series)
	}
	for _, name := range []string{"stormo_data_free_bytes ", `stormo_data_bytes{part="database"} `,
		`stormo_data_bytes{part="archive"} `, `stormo_data_bytes{part="leases"} `} {
		if !strings.Contains(got.body, "\n"+name) {
			t.Errorf("no %s", name)
		}
	}
	e.want(401, e.call("", "GET", "/metrics", nil))
}

func TestLabelsAreEscaped(t *testing.T) {
	if got := label("a\\b\"c\nd"); got != `a\\b\"c\nd` {
		t.Errorf("got %q", got)
	}
}

func TestReadyz(t *testing.T) {
	e := newHTTPEnv(t)
	ready := func() reply {
		return e.send("", "GET", "/readyz", nil, func(r *http.Request) { r.Header.Del(api.HeaderProtocol) })
	}
	if got := e.want(503, ready()); got.body != "not ready\n" {
		t.Errorf("without the assignment loop: %q", got.body)
	}
	e.c.readyWithin = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = e.c.Run(ctx) }()
	e.eventually("ready", func() bool { return ready().status == 200 })
	if got := ready(); got.body != "ready\n" {
		t.Errorf("got %q", got.body)
	}
	cancel()
	<-done
	e.eventually("not ready after the loop stopped", func() bool { return ready().status == 503 })

	e.c.readyWithin = time.Hour
	e.want(200, ready())
	e.must(e.c.store.Close())
	e.want(503, ready())
}
