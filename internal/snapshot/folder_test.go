package snapshot

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A pattern that matches a folder covers what is below it.
func TestExcludeCoversFolders(t *testing.T) {
	for _, pattern := range []string{"private", "private/", "private/*", "private/**", "./private/", "priv*", "**/deep"} {
		dir := gitRepo(t)
		write(t, dir, "private/deep/customers.csv", "x")
		write(t, dir, "privately.txt", "x")
		var warned []string
		m, err := Build(dir, Options{Exclude: []string{pattern}, Warn: func(f string, a ...any) { warned = append(warned, f) }})
		if err != nil || find(m, "private/deep/customers.csv") != nil || len(warned) != 0 {
			t.Errorf("%s: %v, %v, warned %v", pattern, m.Entries, err, warned)
		}
		if find(m, "privately.txt") == nil && pattern != "priv*" {
			t.Errorf("%s: left out too much", pattern)
		}
	}
}

// A pattern that leaves nothing out is told.
func TestExcludeThatMatchesNothingIsTold(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "a.txt", "x")
	var warned []string
	_, err := Build(dir, Options{Exclude: []string{"a.txt", "privat/"}, Warn: func(f string, a ...any) {
		warned = append(warned, fmt.Sprintf(f, a...))
	}})
	if err != nil || len(warned) != 1 || !strings.Contains(warned[0], "snapshot.exclude") || !strings.Contains(warned[0], `"privat/"`) {
		t.Fatal(err, warned)
	}
}

// The warning is given also when the index spares every reading.
func TestExcludeThatMatchesNothingIsToldEachTime(t *testing.T) {
	clock := useClock(t, false)
	dir, index := gitRepo(t), filepath.Join(t.TempDir(), "index")
	clock.jump(3 * time.Second)
	for run := range 3 {
		warned := 0
		_, err := Build(dir, Options{Index: index, Exclude: []string{"privat/"}, Warn: func(string, ...any) { warned++ }})
		if err != nil || warned != 1 || len(readIndex(t, index).Files) != 2 {
			t.Fatalf("run %d: %v, %d warnings", run, err, warned)
		}
	}
}

// A folder in allow covers the tracked files below it, and only those.
func TestAllowCoversFolders(t *testing.T) {
	for _, pattern := range []string{"certs", "certs/"} {
		dir := gitRepo(t)
		write(t, dir, "certs/test/a.pem", "x")
		write(t, dir, "certs/b.key", "x")
		run(t, dir, "git", "add", "-A")
		m, err := Build(dir, Options{Allow: []string{pattern}})
		if err != nil || find(m, "certs/test/a.pem") == nil || find(m, "certs/b.key") == nil {
			t.Fatal(pattern, m.Entries, err)
		}
		write(t, dir, "certs/new.pem", "x")
		var forbidden *ForbiddenError
		if _, err := Build(dir, Options{Allow: []string{pattern}}); !errors.As(err, &forbidden) || !slices.Equal(forbidden.Paths, []string{"certs/new.pem"}) {
			t.Fatal(pattern, err)
		}
	}
}
