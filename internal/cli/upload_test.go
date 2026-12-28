package cli

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// noisy adds n files of 256 KB to the project.
func (w *world) noisy(n int) {
	w.t.Helper()
	for i := range n {
		b := make([]byte, 256<<10)
		_, _ = rand.Read(b)
		write(w.t, filepath.Join(w.app.Cwd, fmt.Sprintf("noise%02d", i)), string(b), 0o644)
	}
}

// onUpload calls f for each stream of contents, with its number from 1.
func (w *world) onUpload(f func(n int64, rw http.ResponseWriter, r *http.Request, real http.Handler)) {
	var n atomic.Int64
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.URL.Path == "/v1/blobs" {
			f(n.Add(1), rw, r, real)
			return
		}
		real.ServeHTTP(rw, r)
	})
}

// The upload goes on from the files that arrived, never from the beginning.
func TestUploadGoesOnAfterACut(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.noisy(8)
	sent := map[string]int{} // whole contents, by hash
	streams := 0
	w.onUpload(func(n int64, rw http.ResponseWriter, r *http.Request, real http.Handler) {
		var whole bytes.Buffer
		var body io.Reader = r.Body
		if n <= 2 { // room for two or three files
			body = io.MultiReader(io.LimitReader(body, 700<<10), iotest.ErrReader(io.ErrUnexpectedEOF))
		}
		r.Body = io.NopCloser(io.TeeReader(body, &whole))
		if n > 2 {
			real.ServeHTTP(rw, r)
		} else {
			real.ServeHTTP(httptest.NewRecorder(), r)
		}
		streams++
		_ = api.ReadContents(&whole, func(sha string, r io.Reader) error {
			if _, err := io.Copy(io.Discard, r); err != nil {
				return err
			}
			sent[sha]++
			return nil
		})
		if n <= 2 {
			panic(http.ErrAbortHandler)
		}
	})
	w.want(model.ExitOK, "run", "lint")
	contains(t, w.errs.String(), "going on with the last", "job 1: lint queued")
	if streams != 3 || len(sent) < 8 {
		t.Errorf("%d streams, %d contents", streams, len(sent))
	}
	for sha, n := range sent {
		if n != 1 {
			t.Errorf("%s arrived %d times", sha, n)
		}
	}
}

// The line comes back a moment after the cut, not at once.
func TestUploadWaitsForTheLineAfterACut(t *testing.T) {
	w := newWorld(t)
	w.app.submitFor = time.Minute // how long it insists is not what is tested, and machines can be slow
	w.agent("n1")
	w.noisy(8)
	lists, streams := 0, 0
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		switch r.URL.Path {
		case "/v1/snapshots":
			if lists++; lists == 2 || lists == 3 {
				panic(http.ErrAbortHandler)
			}
		case "/v1/blobs":
			if streams++; streams == 1 {
				r.Body = io.NopCloser(io.MultiReader(io.LimitReader(r.Body, 700<<10), iotest.ErrReader(io.ErrUnexpectedEOF)))
				real.ServeHTTP(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			}
		}
		real.ServeHTTP(rw, r)
	})
	w.want(model.ExitOK, "run", "lint")
	contains(t, w.errs.String(), "going on with the last", "job 1: lint queued")
	if lists != 4 || streams != 2 {
		t.Errorf("%d lists, %d streams", lists, streams)
	}
}

// The coordinator answers while most of the stream is still to send: the reason
// must arrive, not a broken connection.
func TestRefusedUploadSaysWhy(t *testing.T) {
	w := newWorld(t)
	w.noisy(40)
	w.onUpload(func(n int64, rw http.ResponseWriter, r *http.Request, _ http.Handler) {
		_, _ = io.CopyN(io.Discard, r.Body, n*100_000)
		rw.Header().Set(api.HeaderProtocol, "1")
		rw.WriteHeader(http.StatusInsufficientStorage)
		_, _ = io.WriteString(rw, `{"error":"the disk is full","exit_code":2}`)
	})
	for range 10 {
		w.errs.Reset()
		w.want(model.ExitInfra, "run", "lint")
		contains(t, w.errs.String(), "the disk is full")
	}
}

// A full disk is for a person to solve: the command ends, tries no more and does
// not run the job here.
func TestNoRoomOnTheCoordinator(t *testing.T) {
	for _, path := range []string{"/v1/snapshots", "/v1/blobs"} {
		w := newWorld(t)
		w.agent("n1")
		w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
			if r.URL.Path != path {
				real.ServeHTTP(rw, r)
				return
			}
			rw.Header().Set(api.HeaderProtocol, "1")
			rw.WriteHeader(http.StatusInsufficientStorage)
			_, _ = io.WriteString(rw, `{"error":"the disk of the coordinator is nearly full","exit_code":2}`)
		})
		w.want(model.ExitInfra, "run", "lint")
		contains(t, w.errs.String(), "nearly full", "next: ask the person, then: stormo run lint")
		if n := w.count("POST " + path); n != 1 {
			t.Errorf("%s: %d requests", path, n)
		}
		if w.count("POST /v1/jobs") != 0 || strings.Contains(w.errs.String(), "running on this machine") {
			t.Errorf("%s: went on: %s", path, w.errs)
		}
	}
}

func TestFileChangedDuringTheUpload(t *testing.T) {
	for name, change := range map[string]func(path string) error{
		"longer":  func(p string) error { return os.WriteFile(p, []byte("much longer"), 0o644) },
		"shorter": func(p string) error { return os.WriteFile(p, nil, 0o644) },
		"gone":    os.Remove,
		// a.txt holds one letter.
		"same size": func(p string) error { return os.WriteFile(p, []byte("z"), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
				if r.URL.Path == "/v1/snapshots" {
					if err := change(filepath.Join(w.app.Cwd, "a.txt")); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Error(err)
					}
				}
				real.ServeHTTP(rw, r)
			})
			w.want(model.ExitInfra, "run", "lint")
			contains(t, w.errs.String(), "the file changed while it was being sent", "a.txt")
			if strings.Contains(w.errs.String(), "running on this machine") {
				t.Error("it ran here")
			}
		})
	}
}
