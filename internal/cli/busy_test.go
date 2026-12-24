package cli

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// Too many requests at once are no reason to fail, whichever is the one refused.
func TestCommandsWaitForABusyCoordinator(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	refused := map[string]bool{}
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		w.mu.Lock()
		first := !strings.HasPrefix(r.URL.Path, "/v1/agent/") && !refused[r.URL.Path]
		if first {
			refused[r.URL.Path] = true
		}
		w.mu.Unlock()
		if !first {
			real.ServeHTTP(rw, r)
			return
		}
		rw.Header().Set(api.HeaderProtocol, "1")
		rw.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(rw, `{"error":"too many requests at once","exit_code":2}`)
	})
	w.want(model.ExitOK, "run", "build", "--follow")
	contains(t, w.out.String(), "built", "job 1: succeeded")
	if strings.Contains(w.errs.String(), "too many") {
		t.Errorf("%s", w.errs)
	}
	if got := readFile(t, filepath.Join(w.app.Home, "runs", "1", "artifacts", "out", "app.apk")); got != "apk\n" {
		t.Errorf("artifact %q", got)
	}
	for _, path := range []string{"/v1/snapshots", "/v1/blobs", "/v1/jobs", "/v1/jobs/1", "/v1/jobs/1/log", "/v1/jobs/1/artifacts", "/v1/jobs/1/artifacts/out/app.apk"} {
		if !refused[path] {
			t.Errorf("%s was not asked for", path)
		}
	}
	if _, err := w.core.Job(context.Background(), "2"); err == nil {
		t.Error("a second job exists")
	}
}

func TestHeadersHaveASize(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	returned := make(chan error, 1)
	go func() {
		returned <- serve(ctx, listener, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), log.New(io.Discard, "", 0))
	}()
	defer func() { cancel(); <-returned }()
	// The longest path that a system takes, with every byte escaped.
	for length, want := range map[int]int{3 * 4096: http.StatusOK, 32 << 10: http.StatusRequestHeaderFieldsTooLarge} {
		req, err := http.NewRequestWithContext(t.Context(), "PUT", "http://"+listener.Addr().String()+"/"+strings.Repeat("a", length), http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("0", 64))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%d bytes: status %d, want %d", length, res.StatusCode, want)
		}
	}
}
