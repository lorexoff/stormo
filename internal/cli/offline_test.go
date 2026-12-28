package cli

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// An offline node says since when.
func TestStatusOfflineSince(t *testing.T) {
	seen := time.Now().Add(-4*24*time.Hour - time.Hour)
	n := model.Node{ID: "pc-1", LastSeen: seen}
	if got, want := nodeState(n), "offline for 4 days"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got, want := since(n), " (since "+seen.Local().Format("2006-01-02 15:04")+")"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	for _, n := range []model.Node{{ID: "pc-2"}, {ID: "pc-3", Online: true, LastSeen: seen}} {
		if got := since(n); got != "" {
			t.Errorf("%s: %q", n.ID, got)
		}
	}
}

func TestStatusLineOfAnOfflineNode(t *testing.T) {
	w := newWorld(t)
	seen := time.Now().Add(-90 * time.Minute)
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, strconv.Itoa(api.Protocol))
		_ = json.NewEncoder(rw).Encode(api.Status{Nodes: []model.Node{{ID: "pc-1", LastSeen: seen}}})
	})
	w.want(model.ExitOK, "status")
	contains(t, w.out.String(), "pc-1: offline for 1 h (since "+seen.Local().Format("2006-01-02 15:04")+"), 0 heavy")
	w.want(model.ExitOK, "status", "--brief")
	contains(t, w.out.String(), "warning: pc-1 offline for 1 h\n")
}
