package workspace

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/lorexoff/stormo/internal/snapshot"
)

// ignoresCase asks the disk of the lane: its folder answers to another name.
func (w *Workspace) ignoresCase() bool {
	lane, src := filepath.Split(w.src)
	is, err := os.Lstat(w.src)
	if err != nil {
		return false
	}
	other, err := os.Lstat(filepath.Join(lane, strings.ToUpper(src)))
	return err == nil && os.SameFile(is, other)
}

// clash looks for a file whose name is that of another file or of a folder, but
// for the case, before anything is touched. What else the disk takes for the same,
// such as two ways to write an accent, comes out when the second file is written
// (makeRoom). Two folders become one that holds the files of both, which is
// no loss.
func clash(m snapshot.Manifest, parents map[string]bool) error {
	byName := make(map[string]string, len(m.Entries)+len(parents))
	for _, dir := range slices.Sorted(maps.Keys(parents)) {
		byName[foldCase(dir)] = dir
	}
	var found *snapshot.ClashError
	for _, e := range m.Entries {
		name := foldCase(e.Path)
		other, taken := byName[name]
		switch {
		case !taken:
			byName[name] = e.Path
		case found == nil:
			found = &snapshot.ClashError{A: other, B: e.Path}
		default:
			found.More++
		}
	}
	if found == nil {
		return nil
	}
	return wayOut(found)
}

func wayOut(clash *snapshot.ClashError) error {
	return fmt.Errorf("%w: rename one of them, or run the job on Linux with needs: { os: [linux] }", clash)
}

// foldCase is equal for names that differ only by case.
func foldCase(s string) string {
	return strings.Map(func(r rune) rune {
		if 'a' <= r && r <= 'z' {
			return r - 'a' + 'A'
		}
		if r < unicode.MaxASCII {
			return r
		}
		first := r // of all the forms of the letter
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			first = min(first, f)
		}
		return first
	}, s)
}
