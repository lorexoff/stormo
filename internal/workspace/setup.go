package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/snapshot"
)

var lockfiles = []string{
	"pnpm-lock.yaml", "package-lock.json", "yarn.lock", "pubspec.lock", "composer.lock", "Cargo.lock", "go.sum",
	"bun.lock", "bun.lockb", "uv.lock", "poetry.lock", "Pipfile.lock", "Gemfile.lock",
	"gradle.lockfile", "packages.lock.json", "deno.lock", "npm-shrinkwrap.json", "mix.lock", "Podfile.lock", "pdm.lock",
	"go.work.sum",
}

// Setup is a project setup and what its result depends on.
type Setup struct {
	Command   string
	Manifest  snapshot.Manifest
	Tools     map[string]string // versions of the tools the job needs
	CacheDirs []string          // where the result stays
	Secrets   []string          // names of those it gets
	Inputs    []string          // patterns of other files the command reads
}

// key changes with the command, with any file it reads, and with the names of
// the secrets.
func (s Setup) key() string {
	read := s.inputs()
	secrets := slices.Sorted(slices.Values(s.Secrets))
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q", s.Command, read, slices.Compact(secrets))
	return hex.EncodeToString(h.Sum(nil))
}

// inputs describes the files of the copy that the result of the setup depends
// on: the lockfiles wherever they are, those the command names, those declared.
func (s Setup) inputs() []string {
	entries, _ := index(s.Manifest)
	var files []string
	declared := make([]func(string) bool, len(s.Inputs))
	for i, pattern := range s.Inputs {
		declared[i] = snapshot.Pattern(pattern)
	}
	for _, e := range s.Manifest.Entries {
		name := path.Base(e.Path)
		requirements, _ := path.Match("requirements*.txt", name)
		if requirements || slices.Contains(lockfiles, name) ||
			slices.ContainsFunc(declared, func(match func(string) bool) bool { return match(e.Path) }) {
			files = append(files, e.Path)
		}
	}
	files = append(files, named(s.Command)...)
	var read []string
	seen := map[string]bool{}
	for i := 0; i < len(files); i++ {
		e, ok := entries[files[i]]
		if !ok || seen[e.Path] {
			continue
		}
		seen[e.Path] = true
		read = append(read, fmt.Sprintf("%q %s %q", e.Path, e.SHA256, e.Link))
		if e.Link != "" { // what is read is what it points to
			files = append(files, path.Join(path.Dir(e.Path), e.Link))
		}
	}
	slices.Sort(read)
	return read
}

// named returns what the words of a command may name: paths from the root, or
// from a folder the command enters with cd.
// limit: no shell parsing, a path with spaces or built from variables goes
// in setup.inputs.
func named(command string) []string {
	words := strings.FieldsFunc(command, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(";&|()<>=\"'`", r) })
	dirs := []string{"."}
	cwd := "."
	for i, word := range words {
		if word == "cd" && i+1 < len(words) {
			// After the last folder entered, or from the root again.
			cwd = path.Join(cwd, words[i+1])
			dirs = append(dirs, cwd, path.Clean(words[i+1]))
		}
	}
	var paths []string
	for _, dir := range dirs {
		for _, word := range words {
			paths = append(paths, path.Join(dir, word))
		}
	}
	return paths
}

// setupRecord is the last setup that succeeded. There is only one: a setup
// changes the caches that an earlier one left.
type setupRecord struct {
	Key       string            `json:"key"`
	Tools     map[string]string `json:"tools"`
	CacheDirs []string          `json:"cache_dirs"`
	Present   []string          `json:"present,omitempty"` // the caches it left
}

func (w *Workspace) setupPath() string { return filepath.Join(w.meta, "setup.json") }

func (w *Workspace) lastSetup() setupRecord {
	var r setupRecord
	if b, err := nowait.ReadFile(w.setupPath()); err == nil && json.Unmarshal(b, &r) != nil {
		return setupRecord{} // a corrupt file only costs a setup
	}
	return r
}

func (w *Workspace) forgetSetup() error {
	if err := os.Remove(w.setupPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// caches returns the paths of the lane that are declared caches.
func (w *Workspace) caches(cacheDirs []string) []string {
	var found []string
	// What cannot be listed is not watched.
	_ = filepath.WalkDir(w.src, func(p string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(w.src, p)
		if err != nil || relErr != nil || rel == "." {
			return nil //nolint:nilerr // go on with the rest
		}
		if rel == gitDir && d.IsDir() { // new for each job, whatever its files are called
			return filepath.SkipDir
		}
		if !cached(filepath.ToSlash(rel), cacheDirs) {
			return nil
		}
		found = append(found, rel)
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	return found
}

// SetupDone reports whether the last setup is still good for s.
func (w *Workspace) SetupDone(s Setup) bool {
	last := w.lastSetup()
	if last.Key != s.key() {
		return false
	}
	for _, p := range last.Present {
		// A job may have deleted a cache, and with it what the setup did.
		if _, err := os.Lstat(filepath.Join(w.src, p)); errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	for name, version := range s.Tools {
		if known, ok := last.Tools[name]; !ok || known != version {
			return false
		}
	}
	return true
}

// BeginSetup forgets the last setup, whose result is about to change. Done
// records the new one.
func (w *Workspace) BeginSetup(s Setup) (done func() error, err error) {
	next := setupRecord{Key: s.key(), Tools: map[string]string{}, CacheDirs: s.CacheDirs}
	// The jobs of a project need different tools. Without the versions the
	// others asked about, each would repeat the setup of the one before.
	if last := w.lastSetup(); last.Key == next.Key {
		maps.Copy(next.Tools, last.Tools)
	}
	maps.Copy(next.Tools, s.Tools)
	if err := w.forgetSetup(); err != nil {
		return nil, err
	}
	return func() error {
		next.Present = w.caches(s.CacheDirs)
		b, err := json.Marshal(next)
		if err != nil {
			return err
		}
		return writeFile(w.setupPath(), b)
	}, nil
}

// Changed returns the files of the copy that are no longer what m says. The
// next Sync restores them.
func (w *Workspace) Changed(m snapshot.Manifest) ([]string, error) {
	root, err := openRoot(w.src)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	state := w.loadState()
	files := &folder{root: root}
	defer files.close()
	var changed []string
	for _, e := range m.Entries {
		name := filepath.FromSlash(e.Path)
		if there, _ := current(files, state[e.Path], e); there == nil && !holds(root, name, e) {
			changed = append(changed, e.Path)
		}
	}
	slices.Sort(changed)
	return changed, nil
}

// holds reports whether name has what e says, whatever its time: a command that
// writes a file again as it was changes nothing.
func holds(root *os.Root, name string, e snapshot.Entry) bool {
	info, err := root.Lstat(name)
	if err != nil {
		return false
	}
	if e.Link != "" {
		link, err := root.Readlink(name)
		return err == nil && link == e.Link
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != os.FileMode(e.Mode) {
		return false
	}
	f, err := nowait.OpenIn(root, name)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return err == nil && hex.EncodeToString(h.Sum(nil)) == e.SHA256
}

// Undeclared returns what to add to the caches, so that they cover every file
// that is not in the copy: the next Sync removes those they do not cover.
func (w *Workspace) Undeclared(m snapshot.Manifest, cacheDirs []string) ([]string, error) {
	wanted, parents := index(m)
	found := map[string]bool{}
	err := filepath.WalkDir(w.src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(w.src, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == gitDir || cached(rel, cacheDirs) { // Git makes the first again for each job
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if _, ok := wanted[rel]; ok || d.IsDir() {
			return nil
		}
		// The highest directory without files of the copy, or the file itself.
		for dir := path.Dir(rel); dir != "." && !parents[dir]; dir = path.Dir(dir) {
			rel = dir
		}
		found[rel] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The same name in many places, as in a monorepo, is declared once.
	count := map[string]int{}
	for p := range found {
		count[path.Base(p)]++
	}
	var dirs []string
	for p := range found {
		if count[path.Base(p)] > 1 {
			p = path.Base(p)
		}
		dirs = append(dirs, p)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs), nil
}
