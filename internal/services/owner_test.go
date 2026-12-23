package services

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Two computers of one user have the same paths, and can share a Docker server.
func TestTwoComputersOnOneDocker(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	// It keeps the projects as files: up makes one, down removes it.
	fakeDocker(t, `cd '`+state+`'
case "$*" in
*" config "*) echo '{}' ;;
*" up "*) touch "$3" ;;
*" ps "*) echo '{"Service":"db","State":"running"}' ;;
*" down "*) rm -f "$3" ;;
"compose ls "*) sep='['; for p in *; do [ -e "$p" ] && printf '%s{"Name":"%s"}' "$sep" "$p" && sep=','; done; [ "$sep" = '[' ] && printf '['; echo ']' ;;
esac
`)
	projects := func() string {
		entries, err := os.ReadDir(state)
		must(t, err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return strings.Join(names, " ")
	}
	work := filepath.Join(root, "work") // where each computer has its own
	at := func(computer string, do func()) {
		t.Helper()
		away := filepath.Join(root, computer)
		if _, err := os.Stat(away); err != nil {
			must(t, os.Mkdir(away, 0o700))
		}
		must(t, os.Rename(away, work))
		do()
		must(t, os.Rename(work, away))
	}
	up := func() *Running {
		t.Helper()
		r, err := Up(t.Context(), work, "7", t.TempDir(), &config.Services{Compose: "x.yml"}, []string{"db"}, nil)
		must(t, err)
		return r
	}
	var first string
	at("one", func() { first = up().project })
	at("two", func() {
		r := up()
		if got := projects(); len(strings.Fields(got)) != 2 {
			t.Errorf("after the start of the second: %q", got)
		}
		must(t, r.Down(t.Context()))
		must(t, PruneOrphans(t.Context(), work, nil))
		must(t, PruneLocal(t.Context(), work, func(string) bool { return true }))
	})
	if got := projects(); got != first {
		t.Errorf("the second computer left %q, want %q", got, first)
	}
	at("one", func() { must(t, PruneOrphans(t.Context(), work, nil)) })
	if got := projects(); got != "" {
		t.Errorf("the first computer did not find its own: %q", got)
	}
}

func TestOwnerIsKept(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	dir := t.TempDir()
	file := filepath.Join(dir, ".owner")
	name := named(t, dir, "7")
	info, err := os.Stat(file)
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if again := named(t, dir, "7"); again != name || strings.Count(log.String(), "\n") != 1 {
		t.Errorf("%s became %s, log %q", name, again, log.String())
	}

	// The same home in another folder is another owner.
	copied := t.TempDir()
	b, err := os.ReadFile(file)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(copied, ".owner"), b, 0o600))
	if other := named(t, copied, "7"); other == name {
		t.Errorf("a copy is the same owner, %s", other)
	}

	// Without a good file there is a new owner, who takes nothing of the old one.
	for what, spoil := range map[string]func() error{
		"missing":    func() error { return os.Remove(file) },
		"empty":      func() error { return os.WriteFile(file, nil, 0o600) },
		"cut":        func() error { return os.WriteFile(file, b[:20], 0o600) },
		"not an id":  func() error { return os.WriteFile(file, bytes.Repeat([]byte("x"), len(b)), 0o600) },
		"unreadable": func() error { return os.Chmod(file, 0) },
	} {
		before := named(t, dir, "7")
		log.Reset()
		must(t, spoil())
		after := named(t, dir, "7")
		if after == before || named(t, dir, "7") != after {
			t.Errorf("%s: %s, then %s", what, before, after)
		}
		if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, dir) {
			t.Errorf("%s: log %q", what, got)
		}
	}
}

func TestOwnersThatStartTogetherAgree(t *testing.T) {
	for _, before := range []string{"", "damaged"} {
		dir := t.TempDir()
		if before != "" {
			must(t, os.WriteFile(filepath.Join(dir, ".owner"), []byte(before), 0o600))
		}
		names := make([]string, 16)
		var all sync.WaitGroup
		for i := range names {
			all.Go(func() { names[i], _ = projectName(dir, "7") })
		}
		all.Wait()
		for _, name := range names {
			if name == "" || name != names[0] {
				t.Fatalf("got %q", names)
			}
		}
	}
}
