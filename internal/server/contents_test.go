package server

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/snapshot"
)

// contentStream sends contents under their hashes, or under those in as.
func contentStream(t *testing.T, contents []string, as map[string]string) string {
	t.Helper()
	var out bytes.Buffer
	w := api.NewContentWriter(&out)
	for _, c := range contents {
		name := sha(c)
		if as[c] != "" {
			name = as[c]
		}
		if err := w.Add(name, int64(len(c)), strings.NewReader(c)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// contentsOf reads a whole stream.
func contentsOf(stream string) (got []string, err error) {
	err = api.ReadContents(strings.NewReader(stream), func(_ string, r io.Reader) error {
		b, err := io.ReadAll(r)
		got = append(got, string(b))
		return err
	})
	return got, err
}

func noise(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return string(b)
}

func manifestOf(contents []string) snapshot.Manifest {
	var m snapshot.Manifest
	for i, c := range contents {
		m.Entries = append(m.Entries, snapshot.Entry{Path: string(rune('a' + i)), Mode: 0o644, Size: int64(len(c)), SHA256: sha(c)})
	}
	return m
}

func (e *env) stored() (names []string) {
	e.t.Helper()
	e.must(filepath.WalkDir(filepath.Join(e.dir, "archive"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasSuffix(p, ".json") {
			names = append(names, d.Name())
		}
		return err
	}))
	slices.Sort(names)
	return names
}

func hashes(contents ...string) (out []string) {
	for _, c := range contents {
		out = append(out, sha(c))
	}
	return out
}

// Whatever breaks the stream, what arrived before stays, nothing else does, and
// the coordinator says what is still to send.
func TestUploadKeepsWhatArrived(t *testing.T) {
	contents := []string{"one", noise(storerSize), noise(3 * storerSize), "four", noise(2 * storerSize), "six"}
	whole := contentStream(t, contents, nil)
	for name, tt := range map[string]struct {
		body   io.Reader
		status int
		code   int
	}{
		"cut":     {io.MultiReader(strings.NewReader(whole[:len(whole)-2*storerSize]), errReader{errors.New("cut")}), 400, model.ExitInfra},
		"altered": {strings.NewReader(contentStream(t, contents, map[string]string{contents[4]: sha("another")})), 400, model.ExitInfra},
		"altered small content": {strings.NewReader(contentStream(t, []string{"one", contents[1], contents[2], "four", "bad"},
			map[string]string{"bad": sha("another")})), 400, model.ExitInfra},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "n1")
			e.tokens["n1"] = apiToken // direct sends this one
			if r := e.direct(route{"POST", "/v1/blobs"}, tt.body, -1); r.status != tt.status || r.error(t).ExitCode != tt.code {
				t.Fatalf("%d %s", r.status, r.body)
			}
			want := hashes(contents[:4]...)
			slices.Sort(want)
			if got := e.stored(); !slices.Equal(got, want) {
				t.Errorf("stored %v, want %v", got, want)
			}
			r, err := e.c.PutSnapshot(manifestOf(contents))
			e.must(err)
			if !slices.Equal(r.Missing, hashes(contents[4:]...)) {
				t.Errorf("missing %v", r.Missing)
			}
		})
	}
}

// A node reads the code of the jobs it holds, and no other: neither the list of
// files nor a content. It cannot tell what is not its own from what is not there.
func TestNodeReadsOnlyTheSnapshotsOfItsJobs(t *testing.T) {
	e := newHTTPEnv(t, "n1", "n2")
	mine, other := e.snapshot("x"), e.snapshot("of another project")
	list := func(node, snap string) reply {
		return e.call(e.tokens[node], "GET", "/v1/agent/snapshots/"+snap, nil)
	}
	get := func(node, snap string, shas ...string) reply {
		return e.call(e.tokens[node], "POST", "/v1/agent/blobs", api.ContentsRequest{Snapshot: snap, SHA256: shas})
	}
	allowed := func(when string) {
		t.Helper()
		if m := into[snapshot.Manifest](t, e.want(200, list("n1", mine))); len(m.Entries) != 1 {
			t.Errorf("%s: manifest %+v", when, m)
		}
		if got, err := contentsOf(e.want(200, get("n1", mine, sha("x"))).body); err != nil || !slices.Equal(got, []string{"x"}) {
			t.Errorf("%s: got %q, %v", when, got, err)
		}
	}
	// refused checks that the answer is the one for an id that does not exist.
	refused := func(when, id string, got reply, missing func(id string) reply) {
		t.Helper()
		none := sha("none")
		want := missing(none)
		if got.status != 404 || want.status != 404 || strings.ReplaceAll(got.body, id, none) != want.body {
			t.Errorf("%s: %d %s, but %d %s for what does not exist", when, got.status, got.body, want.status, want.body)
		}
	}
	refusedAll := func(when, node, snap string) {
		t.Helper()
		refused(when+", list", snap, list(node, snap), func(id string) reply { return list(node, id) })
		refused(when+", contents", snap, get(node, snap, sha("x")), func(id string) reply { return get(node, id, sha("x")) })
	}

	refusedAll("no job", "n1", mine)
	e.submit(e.request("test"))
	refusedAll("job in the queue", "n1", mine)
	a := e.tryPoll("n1")
	allowed("assigned")
	e.must(e.c.Confirm(t.Context(), "n1", a.Lease))
	allowed("started")
	refusedAll("job of another node", "n2", mine)
	refusedAll("another snapshot", "n1", other)
	for name, id := range map[string]string{"content of another snapshot": sha("of another project"), "not a hash": "../x"} {
		// The first one is good: nothing of it may come.
		refused(name, id, get("n1", mine, sha("x"), id), func(id string) reply { return get("n1", mine, sha("x"), id) })
	}
	if r := get("n1", mine, slices.Repeat([]string{sha("x")}, api.MaxContents+1)...); r.status != 413 {
		t.Errorf("too many: %d %s", r.status, r.body)
	}

	e.must(e.c.Complete(t.Context(), "n1", a.Lease, model.Outcome{Success: true}))
	refusedAll("job over", "n1", mine)
	id := e.submit(e.request("again"))
	e.start("n1")
	allowed("a second job")
	// Some heartbeats late, but the job may still be running there.
	for e.job(id).Attempts[0].State != model.AttemptSuspect {
		e.clk.add(5 * time.Second)
		e.must(e.c.Tick(t.Context()))
	}
	allowed("suspect")
	e.must(e.c.Cancel(t.Context(), id))
	refusedAll("job cancelled", "n1", mine)
}

// download returns the answer while it still comes.
func (e *httpEnv) download(snap string, contents ...string) (*http.Response, error) {
	e.t.Helper()
	b, err := json.Marshal(api.ContentsRequest{Snapshot: snap, SHA256: hashes(contents...)})
	e.must(err)
	req, err := http.NewRequestWithContext(e.t.Context(), "POST", e.url+"/v1/agent/blobs", bytes.NewReader(b))
	e.must(err)
	req.Header.Set("Authorization", "Bearer "+e.tokens["n1"])
	req.Header.Set(api.HeaderProtocol, "1")
	return e.client.Do(req)
}

// What a stream has no room for is left to the next one, without an error.
func TestFullStreamEndsWell(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	contents := []string{"0123456789", "abcdefghij", "ABCDEFGHIJ"}
	r, err := e.c.PutSnapshot(manifestOf(contents))
	e.must(err)
	for _, c := range contents {
		e.must(e.c.PutBlob(sha(c), strings.NewReader(c)))
	}
	req := e.request("test")
	req.SnapshotID = r.ID
	e.submit(req)
	e.start("n1")
	for limit, want := range map[int64][]string{30: contents, 29: contents[:2], 20: contents[:2], 19: contents[:1]} {
		e.c.maxStream = limit
		body := e.want(200, e.call(e.tokens["n1"], "POST", "/v1/agent/blobs", api.ContentsRequest{Snapshot: r.ID, SHA256: hashes(contents...)})).body
		if got, err := contentsOf(body); err != nil || !slices.Equal(got, want) {
			t.Errorf("limit %d: %q, %v", limit, got, err)
		}
	}
}

// A token changed during a long download stops it at the next content.
func TestRevokedNodeStopsReceiving(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	contents := []string{"first", noise(4 << 20), "last"}
	r, err := e.c.PutSnapshot(manifestOf(contents))
	e.must(err)
	for _, c := range contents {
		e.must(e.c.PutBlob(sha(c), strings.NewReader(c)))
	}
	req := e.request("test")
	req.SnapshotID = r.ID
	e.submit(req)
	e.start("n1")

	res, err := e.download(r.ID, contents...)
	e.must(err)
	defer res.Body.Close()
	n := 0
	err = api.ReadContents(res.Body, func(string, io.Reader) error {
		if n == 0 {
			e.must(e.c.RemoveNode(t.Context(), "n1"))
		}
		n++
		return nil
	})
	if !errors.Is(err, api.ErrStream) || n > 2 {
		t.Fatalf("%d contents, %v", n, err)
	}
}

func TestDownloadBreaksOnDamagedContent(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	e.started()
	path := filepath.Join(e.dir, "archive", "blobs", sha("x")[:2], sha("x"))
	e.must(os.WriteFile(path, []byte("evil"), 0o600))
	res, err := e.download(manifest("x").ID(), "x")
	if err == nil {
		defer res.Body.Close()
		err = api.ReadContents(res.Body, func(string, io.Reader) error { return nil })
	}
	if err == nil {
		t.Error("damaged content arrived as good")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the damaged content is still there: %v", err)
	}
}
