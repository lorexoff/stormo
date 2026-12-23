package workspace

import (
	"io"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/snapshot"
)

// The agent dies (no state saved) after each number of files, with an older copy
// below, and then gets the new copy or the old one again.
func TestSyncAfterADeathHalfway(t *testing.T) {
	s := source{}
	old := []snapshot.Entry{s.entry("a", "1"), s.entry("b", "2"), s.entry("d/c", "3"), s.entry("d/e", "1")}
	next := []snapshot.Entry{s.entry("a", "4"), s.entry("b", "1"), s.entry("d/c", "4"), s.entry("d/x", "3"), s.entry("y", "2")}
	for stop := range 5 {
		for _, then := range [][]snapshot.Entry{old, next} {
			w := open(t)
			mustSync(t, w, s, nil, old...)
			func() {
				defer func() { _ = recover() }()
				_ = w.Sync(manifest(next...), func(shas []string, save func(string, io.Reader) error) error {
					for i, sha := range shas {
						if i == stop {
							panic("killed")
						}
						if err := save(sha, strings.NewReader(s[sha])); err != nil {
							t.Fatal(err)
						}
					}
					panic("killed at the end")
				}, nil)
			}()
			mustSync(t, w, s, nil, then...)
			for _, e := range then {
				if read(t, w, e.Path) != s[e.SHA256] {
					t.Errorf("stop %d: %s wrong", stop, e.Path)
				}
			}
			for _, p := range []string{"d/e", "d/x", "y"} {
				want := false
				for _, e := range then {
					want = want || e.Path == p
				}
				if exists(w, p) != want {
					t.Errorf("stop %d: %s exists=%v", stop, p, !want)
				}
			}
		}
	}
}
