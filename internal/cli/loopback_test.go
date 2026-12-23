package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/model"
)

// A string with a loopback address works on this machine only.
func TestLoopbackAddressIsNoticed(t *testing.T) {
	w := newWorld(t) // on 127.0.0.1
	w.want(model.ExitOK, "node", "enroll", "n1")
	contains(t, w.errs.String(), "this machine only", "--listen", "--url")
	if strings.Contains(w.out.String(), "--listen") {
		t.Errorf("the notice is in the output: %s", w.out)
	}
	w.core.Announce("build.example.com:7711", fingerprint)
	w.want(model.ExitOK, "node", "enroll", "n2")
	if strings.Contains(w.errs.String(), "this machine only") {
		t.Errorf("noticed for another address: %s", w.errs)
	}

	l := newLocal(t)
	data := filepath.Join(l.app.Home, "server")
	start := func(args ...string) string {
		stop := l.started(append([]string{"server", "--listen", "127.0.0.1:0"}, args...)...)
		l.listening(data)
		stop()
		return l.errs.String()
	}
	contains(t, start(), "this machine only", "--listen", "--url")
	if got := start(); strings.Contains(got, "this machine only") {
		t.Errorf("noticed at every start: %s", got)
	}
	l.app.Home = t.TempDir()
	data = filepath.Join(l.app.Home, "server")
	if got := start("--url", "build.example.com:7711"); strings.Contains(got, "this machine only") {
		t.Errorf("noticed for another address: %s", got)
	}
}
