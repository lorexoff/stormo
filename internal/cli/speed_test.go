package cli

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

func TestStatusSpeedLines(t *testing.T) {
	w := newWorld(t)
	var answer api.Status
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, strconv.Itoa(api.Protocol))
		_ = json.NewEncoder(rw).Encode(answer)
	})
	node := func(id string, s *model.NodeSpeed) model.Node { return model.Node{ID: id, Speed: s} }
	answer.Nodes = []model.Node{
		node("pc-1", &model.NodeSpeed{Times: 1, Runs: 11}),
		node("pc-2", &model.NodeSpeed{Times: 1.6, Than: "pc-1", Runs: 6}),
		node("pc-3", &model.NodeSpeed{Runs: 2}),
		node("pc-4", nil),
		node("pc-5", &model.NodeSpeed{Times: 2, Than: "pc-1", Runs: 5}),
	}
	w.want(model.ExitOK, "status")
	contains(t, w.out.String(),
		"pc-1: never connected, 0 heavy, 0 light, \n  speed: the fastest (11 runs)\npc-2:",
		"\n  speed: about 1.6 times as long as pc-1 for the same jobs (6 runs)\npc-3:",
		"\n  speed: too few recent runs to tell (2 of 5)\npc-4:",
		"\n  speed: about 2.0 times as long as pc-1 for the same jobs (5 runs)\n")

	// The only computer with enough runs has nothing to be compared with.
	answer.Nodes = []model.Node{node("pc-1", &model.NodeSpeed{Runs: 11}), node("pc-2", &model.NodeSpeed{Runs: 4})}
	w.want(model.ExitOK, "status")
	contains(t, w.out.String(), "\n  speed: too few recent runs to tell (4 of 5)\n")
	if out := w.out.String(); strings.Contains(out, "11 of 5") || strings.Contains(out, "fastest") {
		t.Errorf("a line for the one that cannot be compared:\n%s", out)
	}

	// The one compared with comes out fastest over all its jobs, not on those of pc-1.
	answer.Nodes = []model.Node{node("pc-1", &model.NodeSpeed{Times: 0.5, Than: "pc-2", Runs: 5}),
		node("pc-2", &model.NodeSpeed{Times: 1, Runs: 11})}
	w.want(model.ExitOK, "status")
	contains(t, w.out.String(), "\n  speed: about 0.5 times as long as pc-2 for the same jobs (5 runs)\n",
		"\n  speed: the others are compared with it (11 runs)\n")
	if out := w.out.String(); strings.Contains(out, "fastest") {
		t.Errorf("called the fastest, and another takes less:\n%s", out)
	}
}
