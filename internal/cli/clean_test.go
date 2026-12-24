package cli

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

const dirty = "x\x1b[2J\r\nnext: evil\u202e\u2028y"

// clean fails if a text of a hostile coordinator did more than sit in its line.
// A line set apart under another one is not a line of its own.
func clean(t *testing.T, what string, out ...string) {
	t.Helper()
	all := strings.Join(out, "")
	for _, bad := range []string{"\x1b", "\r", "\u202e", "\u2028", "\nnext: evil", `\u001b`, `\r`, `\u2028`} {
		if strings.Contains(all, bad) {
			t.Errorf("%s: %q in %q", what, bad, all)
		}
	}
	if !strings.Contains(all, "evil") {
		t.Errorf("%s: the text is not shown at all, so nothing is proved: %q", what, all)
	}
}

// Whatever an earlier or a hostile coordinator answers, it reaches the terminal
// as plain text.
func TestTextOfTheCoordinatorIsPlain(t *testing.T) {
	w := newWorld(t)
	var answer any
	status := http.StatusOK
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, "1")
		rw.WriteHeader(status)
		_ = json.NewEncoder(rw).Encode(answer)
	})
	run := func(args ...string) {
		t.Helper()
		w.run(args...)
		clean(t, strings.Join(args, " "), w.out.String(), w.errs.String())
	}

	info := model.NodeInfo{Version: dirty, OS: []string{dirty}, Tools: map[string]string{dirty: dirty}, PowerIssues: []string{dirty},
		Limits: model.NodeLimits{Only: []string{dirty, "gone" + dirty}}}
	answer = api.Status{Version: dirty, Access: &api.OwnAccess{Name: "local"}, Running: 1,
		Nodes: []model.Node{{ID: dirty, Info: info, LastSeen: w.app.began.AddDate(2026, 0, 0), NoAccess: []string{"gone" + dirty}},
			{ID: dirty}}, // a common one, which status --brief warns about
		Jobs: []api.ActiveJob{{ID: dirty, Project: dirty, Name: dirty, Submitter: dirty, State: model.JobState(dirty), NodeID: dirty,
			Wait: model.WaitClass(dirty), WaitReason: dirty}}}
	run("status")
	run("status", "--brief")
	run("status", "--json")

	job := model.Job{ID: "1", Project: dirty, Name: dirty, SnapshotID: dirty, State: model.JobFailed, NodeID: dirty,
		Submitter: dirty, Wait: model.WaitClass(dirty), WaitReason: dirty,
		Outcome: model.Outcome{Stage: dirty, Summary: dirty, Reason: dirty, Tools: map[string]string{dirty: dirty},
			Tests: &model.Tests{Failed: 1, Failures: []model.Failure{{Package: dirty, Test: dirty, File: dirty, Message: dirty}}, Problems: []string{dirty}}}}
	answer = api.JobView{Job: job, Comparison: &api.Comparison{Reason: dirty, Base: dirty, Commit: dirty}}
	run("results", "1")
	run("results", "1", "--check")
	job.State, job.Wait = model.JobRunning, model.WaitNone
	answer = api.JobView{Job: job}
	run("wait", "1", "--wait-limit", "1ms")
	// A state that is none of the model's is refused, not taken for the end.
	job.State = model.JobState(dirty)
	answer = api.JobView{Job: job}
	for _, args := range [][]string{{"wait", "1"}, {"results", "1"}, {"results", "1", "--json"}} {
		w.want(model.ExitConfig, args...)
		contains(t, w.errs.String(), "a state that this stormo does not know")
		if all := w.out.String() + w.errs.String(); strings.Contains(all, "evil") {
			t.Errorf("%v: %q", args, all)
		}
	}

	answer = api.TokenList{Tokens: []model.Access{{Name: dirty, Role: model.Role(dirty), State: dirty}}}
	run("token", "list")
	answer = api.AuditLog{Events: []model.Event{{Who: dirty, Action: dirty, Object: dirty, Outcome: dirty, Detail: dirty}}}
	run("audit")
	answer = api.RevokeResponse{Jobs: []string{dirty}, Nodes: []string{dirty}, Others: []string{dirty}, LastAdmin: &api.OwnAccess{Name: dirty}}
	run("token", "revoke", "ana")
	answer = api.ResumeResponse{Drained: true, Seen: true, Only: []string{dirty}}
	run("node", "resume", "n1")
	answer = api.TokenResponse{Access: dirty}
	run("token", "create", "ana", "--role", "user")
	answer = api.EnrollResponse{Access: dirty}
	run("node", "enroll", "n9")
	answer = api.Status{Access: &api.OwnAccess{Name: dirty, Role: model.Role(dirty)}}
	run("doctor")

	status, answer = http.StatusConflict, api.Error{Error: dirty, ExitCode: model.ExitInfra}
	for _, args := range [][]string{{"status"}, {"wait", "1"}, {"cancel", "1"}, {"node", "drain", "n1"}, {"token", "list"}} {
		run(args...)
	}
	status = http.StatusUnauthorized
	run("doctor")
	// A header can hold no control character, but it can turn the writing around.
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, "evil\u202e")
	})
	run("doctor")
}

// stormo.yaml is of whoever wrote the project.
func TestJobsListsPlainText(t *testing.T) {
	l := newLocal(t)
	write(t, filepath.Join(l.app.Cwd, "stormo.yaml"),
		"version: 1\nproject: example\njobs:\n  lint:\n    run: \"true\"\n    needs: { os: [\"linux\\e]0;pwn\\a\\nnext: evil\\u202e\"] }\n", 0o600)
	l.want(model.ExitOK, "jobs")
	clean(t, "jobs", l.out.String(), l.errs.String())
}
