package store

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

func (e *env) access(name string, role model.Role, validity time.Duration) {
	e.t.Helper()
	e.must(e.s.AddAccess(e.t.Context(), name, "t-"+name, role, validity))
}

func (e *env) revoke(name string) Revoked {
	e.t.Helper()
	r, err := e.s.RevokeAccess(As(e.t.Context(), "access:root"), name)
	e.must(err)
	return r
}

// events lists the audit log as "who action object outcome detail count".
func (e *env) events() []string {
	e.t.Helper()
	all, _, err := e.s.Audit(e.t.Context(), time.Time{}, time.Time{}, 1000)
	e.must(err)
	var got []string
	for _, v := range all {
		got = append(got, strings.TrimSpace(strings.Join([]string{v.Who, v.Action, v.Object, v.Outcome, v.Detail}, " ")))
	}
	return got
}

func TestAccessLivesUntilItExpiresOrIsRevoked(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	e.access("root", model.RoleAdmin, 0)
	e.access("bob", model.RoleUser, time.Hour)
	state := func(name string) string {
		a, err := e.s.AccessByToken(ctx, "t-"+name)
		e.must(err)
		return a.State
	}
	if a, err := e.s.AccessByToken(ctx, "t-bob"); err != nil || a.Name != "bob" || a.Role != model.RoleUser ||
		!a.Created.Equal(e.clk.now()) || !a.Expires.Equal(e.clk.now().Add(time.Hour)) || a.State != model.AccessValid {
		t.Errorf("%+v %v", a, err)
	}
	e.clk.add(time.Hour - 1)
	if state("bob") != model.AccessValid {
		t.Error("expired too early")
	}
	e.clk.add(1)
	if state("bob") != model.AccessExpired || state("root") != model.AccessValid {
		t.Error("bob must be expired, and root not")
	}
	// A clock that was wrong for a while costs nothing.
	e.clk.add(-time.Hour)
	if state("bob") != model.AccessValid {
		t.Error("lost to a clock that jumped")
	}
	e.revoke("bob")
	if state("bob") != model.AccessRevoked {
		t.Error("not revoked")
	}
	if _, err := e.s.RevokeAccess(ctx, "bob"); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoked twice: %v", err)
	}
	if _, err := e.s.AccessByToken(ctx, "h-n1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the token of a node is an access: %v", err)
	}
	// Jobs and the audit log go by the name: it never means somebody else.
	if err := e.s.AddAccess(ctx, "bob", "other", model.RoleUser, 0); !errors.Is(err, ErrExists) {
		t.Errorf("the name of a revoked access was given again: %v", err)
	}
}

func TestTheLastAdminStays(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	e.access("a", model.RoleAdmin, 0)
	e.access("b", model.RoleAdmin, time.Hour)
	e.access("u", model.RoleUser, 0)
	e.clk.add(2 * time.Hour) // b does not count any more
	if _, err := e.s.RevokeAccess(ctx, "a"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("err = %v", err)
	}
	e.revoke("b")
	e.revoke("u")

	// Two admins that revoke each other at once: one stays.
	e.access("c", model.RoleAdmin, 0)
	var errs [2]error
	var wg sync.WaitGroup
	for i, name := range []string{"a", "c"} {
		wg.Go(func() { _, errs[i] = e.s.RevokeAccess(ctx, name) })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs[:]...), ErrLastAdmin) {
		t.Errorf("errors %v", errs)
	}
}

func TestLocalAccess(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	set := func(hash string, want bool) {
		t.Helper()
		if ok, err := e.s.SetLocal(ctx, hash); err != nil || ok != want {
			t.Fatalf("SetLocal(%s) = %v, %v", hash, ok, err)
		}
	}
	set("one", true)
	if a, err := e.s.AccessByToken(ctx, "one"); err != nil || a.Name != model.LocalAccess || a.Role != model.RoleAdmin {
		t.Fatalf("%+v %v", a, err)
	}
	rows := len(e.events())
	set("one", true)
	if len(e.events()) != rows {
		t.Error("a start that changes nothing is in the audit log")
	}
	// Who deletes the file api-token gets a new one, and the old one stops working.
	set("two", true)
	if _, err := e.s.AccessByToken(ctx, "one"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the old token works: %v", err)
	}
	e.access("root", model.RoleAdmin, 0)
	e.revoke(model.LocalAccess)
	set("two", false)
	set("three", false) // a restart never brings it back
	if _, err := e.s.AccessByToken(ctx, "three"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a revoked access is back: %v", err)
	}
}

func TestOnlyTheOwnerCancels(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{Submitter: "alice"})
	if err := e.s.CancelOwn(t.Context(), id, "bob"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("err = %v", err)
	}
	e.wantJob(id, "queued")
	if err := e.s.CancelOwn(t.Context(), "99", "bob"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	e.must(e.s.CancelOwn(t.Context(), id, "alice"))
	e.wantJob(id, "cancelled")
}

func TestJobsBeforeTheAccessesAreOfLocal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	clk := newClock()
	s, err := open(path, clk.now, migrations[:3], "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO jobs (project, name, snapshot_id, key, idempotency_key, submitter, source, setup, forced_node,
		fresh, spec, wait_since, created) VALUES ('p', 'test', 's', 'k', 'i', 'api', 'w', '', '', 0, '{}', ?1, ?1)`, stamp(clk.now())); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = OpenUnsynced(path, clk.now); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, j := range []NewJob{{Key: "k", Submitter: "local"}, {IdempotencyKey: "i", Submitter: "local"}} {
		if id, err := s.Existing(t.Context(), j); err != nil || id != "1" {
			t.Errorf("%+v: %q %v", j, id, err)
		}
	}
	if id, err := s.Existing(t.Context(), NewJob{Key: "k", IdempotencyKey: "i", Submitter: "bob"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("shared with another access: %q %v", id, err)
	}
}

func TestAuditTellsWhoDidWhat(t *testing.T) {
	e := newEnv(t)
	before := len(e.events())
	ctx := As(t.Context(), "access:root")
	e.must(e.s.AddAccess(ctx, "bob", "t", model.RoleUser, 0))
	e.must(e.s.AddCode(ctx, "code", "n4", false, time.Minute))
	_, _, err := e.s.UseCode(t.Context(), "code", "token")
	e.must(err)
	e.must(e.s.AddCode(ctx, "again", "n4", true, time.Minute))
	_, _, err = e.s.UseCode(t.Context(), "again", "token2")
	e.must(err)
	e.must(e.s.SetDrained(ctx, "n4", true))
	e.must(e.s.SetDrained(ctx, "n4", false))
	id, _, err := e.s.Enqueue(As(t.Context(), "access:bob"), NewJob{Project: "example", Name: "test", Submitter: "bob", Key: "k"})
	e.must(err)
	_, existed, err := e.s.Enqueue(As(t.Context(), "access:bob"), NewJob{Project: "example", Name: "test", Submitter: "bob", Key: "k"})
	if e.must(err); !existed {
		t.Fatal("not shared")
	}
	lease := e.start(id, "n1")
	e.must(e.s.Complete(As(t.Context(), "node:n1"), "n1", lease, failure(model.CauseCommand)))
	other := e.enqueue(NewJob{Project: "example", Name: "lint", Submitter: "bob"})
	e.must(e.s.CancelOwn(As(t.Context(), "access:bob"), other, "bob"))
	e.must(e.s.Cancel(ctx, other)) // over already: nothing happens
	e.must(e.s.RemoveNode(ctx, "n4"))
	e.revoke("bob")

	want := []string{
		"access:root access.created access:bob ok role user",
		"access:root node.invited node:n4 ok",
		"node:n4 node.joined node:n4 ok",
		"access:root node.invited node:n4 ok replace",
		"node:n4 node.replaced node:n4 ok",
		"access:root node.drained node:n4 ok",
		"access:root node.resumed node:n4 ok",
		"access:bob job.submitted job:1 ok example/test",
		"node:n1 job.finished job:1 failed example/test",
		"coordinator job.submitted job:2 ok example/lint",
		"access:bob job.cancelled job:2 cancelled example/lint",
		"access:root node.removed node:n4 ok",
		"access:root access.revoked access:bob ok",
	}
	if got := e.events()[before:]; !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// What did not happen leaves no row, and what cannot be told does not happen.
func TestAuditIsPartOfTheChange(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{Submitter: "a"})
	rows := len(e.events())
	if err := e.s.SetDrained(t.Context(), "nope", true); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if got := e.events(); len(got) != rows {
		t.Errorf("a refused change is told: %v", got[rows:])
	}
	if _, err := e.s.db.Exec(`CREATE TRIGGER full BEFORE INSERT ON audit BEGIN SELECT raise(ABORT, 'no room'); END`); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Cancel(t.Context(), id); err == nil {
		t.Error("cancelled without a row")
	}
	e.wantJob(id, "queued")
	if err := e.s.AddAccess(t.Context(), "bob", "t", model.RoleUser, 0); err == nil {
		t.Error("created without a row")
	}
	if all, err := e.s.Accesses(t.Context()); err != nil || len(all) != 0 {
		t.Errorf("%v %v", all, err)
	}
}

func TestAuditSinceAndLimit(t *testing.T) {
	e := newEnv(t)
	e.clk.add(time.Hour)
	at := e.clk.now()
	for range 3 {
		e.enqueue(NewJob{})
	}
	if got, more, err := e.s.Audit(t.Context(), at, time.Time{}, 3); err != nil || more || len(got) != 3 || got[0].Object != "job:1" || !got[0].Time.Equal(at) {
		t.Errorf("%+v %v %v", got, more, err)
	}
	// The latest ones, in the order they happened.
	if got, more, err := e.s.Audit(t.Context(), at, time.Time{}, 2); err != nil || !more || len(got) != 2 || got[0].Object != "job:2" || got[1].Object != "job:3" {
		t.Errorf("%+v %v %v", got, more, err)
	}
}

func TestNoteAccesses(t *testing.T) {
	e := newEnv(t)
	e.access("bob", model.RoleUser, 0)
	rows := len(e.events())
	used := e.clk.now().Add(-time.Second)
	e.must(e.s.NoteAccesses(t.Context(), map[string]time.Time{"bob": used}, 0, ""))
	if a, err := e.s.AccessByToken(t.Context(), "t-bob"); err != nil || !a.LastUsed.Equal(used) {
		t.Errorf("%+v %v", a, err)
	}
	if len(e.events()) != rows {
		t.Error("a use is in the audit log")
	}
	e.must(e.s.NoteAccesses(t.Context(), nil, 12, "unknown"))
	all, _, err := e.s.Audit(t.Context(), time.Time{}, time.Time{}, 1000)
	e.must(err)
	if last := all[len(all)-1]; last.Who != "unknown" || last.Action != "access.refused" || last.Outcome != "refused" || last.Count != 12 || all[0].Count != 1 {
		t.Errorf("%+v", last)
	}
}

// The recovery works on the database of a running coordinator: both see what the
// other writes, and neither creates or migrates anything.
func TestOpenExisting(t *testing.T) {
	e := newEnvOn(t, Open)
	other, err := OpenExisting(e.path, e.clk.now)
	e.must(err)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 20 {
			e.enqueue(NewJob{})
		}
	})
	for _, name := range []string{"a", "b", "c", "d"} {
		e.must(other.AddAccess(t.Context(), name, "t-"+name, model.RoleAdmin, 0))
	}
	wg.Wait()
	e.must(other.Close())
	if a, err := e.s.AccessByToken(t.Context(), "t-d"); err != nil || a.Role != model.RoleAdmin {
		t.Errorf("%+v %v", a, err)
	}

	missing := filepath.Join(t.TempDir(), "stormo.db")
	if _, err := OpenExisting(missing, e.clk.now); err == nil {
		t.Error("opened what is not there")
	}
	if m, _ := filepath.Glob(missing + "*"); len(m) != 0 {
		t.Errorf("created %v", m)
	}
	old := filepath.Join(t.TempDir(), "old.db")
	s, err := open(old, e.clk.now, migrations[:3], "")
	e.must(err)
	e.must(s.Close())
	if _, err := OpenExisting(old, e.clk.now); err == nil || !strings.Contains(err.Error(), "start \"stormo server\" once") {
		t.Errorf("an old database: %v", err)
	}
	if m, _ := filepath.Glob(old + ".v*"); len(m) != 0 {
		t.Errorf("migrated: %v", m)
	}
}

// The invitations go with the admin, who may have made them, and with
// nobody else.
func TestInvitationsGoWithTheAdmin(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	e.access("root", model.RoleAdmin, 0)
	e.access("bad", model.RoleAdmin, 0)
	e.access("bob", model.RoleUser, 0)
	e.must(e.s.AddCode(ctx, "late", "n6", false, time.Minute))
	e.clk.add(time.Minute)
	e.must(e.s.AddCode(ctx, "used", "n7", false, time.Hour))
	if _, _, err := e.s.UseCode(ctx, "used", "token"); err != nil {
		t.Fatal(err)
	}
	e.must(e.s.AddCode(ctx, "one", "n8", false, time.Hour))
	e.must(e.s.AddCode(ctx, "two", "n1", true, time.Hour))
	if r := e.revoke("bob"); r.Invitations != 0 {
		t.Errorf("%d invitations went with a user", r.Invitations)
	}
	if r := e.revoke("bad"); r.Invitations != 2 {
		t.Errorf("%d invitations, want 2", r.Invitations)
	}
	for _, code := range []string{"one", "two"} {
		if _, _, err := e.s.UseCode(ctx, code, "other"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s still lets a node in: %v", code, err)
		}
	}
	if _, _, err := e.s.UseCode(ctx, "used", "token"); err != nil {
		t.Errorf("a join whose answer was lost: %v", err)
	}
	all, _, err := e.s.Audit(ctx, time.Time{}, time.Time{}, 1000)
	e.must(err)
	last := all[len(all)-1]
	if last.Action != "node.uninvited" || last.Who != "access:root" || last.Count != 2 || last.Detail != "n1, n8" {
		t.Errorf("%+v", last)
	}
	e.access("bad-2", model.RoleAdmin, 0)
	rows := len(e.events())
	if r := e.revoke("bad-2"); r.Invitations != 0 || len(e.events()) != rows+1 {
		t.Errorf("%d invitations, %v", r.Invitations, e.events()[rows:])
	}
}

// To revoke the last admin that does not expire is allowed, but whoever does it
// is told that nobody will be an admin soon.
func TestTheAdminsLeftExpire(t *testing.T) {
	e := newEnv(t)
	for name, validity := range map[string]time.Duration{"a": 0, "b": 0, "soon": time.Minute, "later": time.Hour} {
		e.access(name, model.RoleAdmin, validity)
	}
	e.access("bob", model.RoleUser, 0)
	if r := e.revoke("a"); r.LastAdmin.Name != "" {
		t.Errorf("b does not expire, and %+v was named", r.LastAdmin)
	}
	if r := e.revoke("b"); r.LastAdmin.Name != "later" || !r.LastAdmin.Expires.Equal(e.clk.now().Add(time.Hour)) {
		t.Errorf("last admin %+v", r.LastAdmin)
	}
	if r := e.revoke("bob"); r.LastAdmin.Name != "" {
		t.Errorf("no admin went, and %+v was named", r.LastAdmin)
	}
}

// From the oldest row of an answer one gets to those before it,
// and none is left out, also when a whole change has the same time.
func TestAuditGoesBack(t *testing.T) {
	e := newEnv(t)
	at := e.clk.now().Add(time.Hour)
	for range 5 {
		e.clk.add(time.Hour)
		e.enqueue(NewJob{})
		e.enqueue(NewJob{})
	}
	seen := map[string]bool{}
	until := time.Time{}
	for range 20 {
		got, more, err := e.s.Audit(t.Context(), at, until, 3)
		e.must(err)
		for _, v := range got {
			seen[v.Object] = true
		}
		if !more {
			break
		}
		until = got[0].Time
	}
	if len(seen) != 10 {
		t.Errorf("seen %d of 10: %v", len(seen), seen)
	}
}
