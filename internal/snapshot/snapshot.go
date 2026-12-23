// Package snapshot captures the working tree, uncommitted changes included,
// as a content-addressed manifest.
package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/platform"
)

// Entry is one file or symlink. Symlinks carry Link and no content hash.
type Entry struct {
	Path   string `json:"path"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
	Link   string `json:"link,omitempty"`
}

// Manifest lists entries sorted by Path.
type Manifest struct {
	Entries []Entry `json:"entries"`
}

// Options tunes Build. Exclude holds patterns of repo-relative paths to leave
// out, where `*` stays within a segment and `**` does not; one that matches a
// folder covers what is below it. Allow holds paths that look like signing
// material but are declared safe, such as a public test certificate, or the
// folders that hold them. Index is a file that remembers the hash of unchanged
// files between runs; without it every file is read.
type Options struct {
	Exclude []string
	Allow   []string
	Index   string
	// Warn, if set, is told what the user may want to correct.
	Warn func(format string, args ...any)
	// Hidden, if set, is called when git was told not to look for changes in some
	// files: then Head cannot tell whether the copy is that of the commit.
	Hidden func()
}

// some names the first paths and counts the others: a folder can hold thousands.
func some(paths []string) string {
	const most = 20
	if n := len(paths) - most; n > 0 {
		return strings.Join(paths[:most], ", ") + fmt.Sprintf(" and %d more", n)
	}
	return strings.Join(paths, ", ")
}

// accessSuffix is how the files with an access string are called, by habit.
const accessSuffix = ".access"

// ForbiddenError lists signing material and access strings found in the tree.
type ForbiddenError struct{ Paths []string }

func (e *ForbiddenError) Error() string {
	var keys, access []string
	for _, p := range e.Paths {
		if strings.HasSuffix(strings.ToLower(p), accessSuffix) {
			access = append(access, p)
		} else {
			keys = append(keys, p)
		}
	}
	var says []string
	if len(keys) > 0 {
		says = append(says, "signing material must not leave this machine: "+some(keys)+
			"; list a public test file in snapshot.allow of "+config.ProjectFile+", or leave it out with snapshot.exclude")
	}
	if len(access) > 0 {
		says = append(says, "access strings of Stormo must not leave this machine: "+some(access)+
			"; move them out of the project, or if they are something else list them in snapshot.allow of "+config.ProjectFile)
	}
	return strings.Join(says, ". ")
}

// NestedError lists submodules and nested repositories: git names only their
// directory, so their files would be missing from the copy.
type NestedError struct{ Paths []string }

func (e *NestedError) Error() string {
	return "submodules and nested repositories are not copied: " + some(e.Paths) +
		"; make their files part of the project, or list them in snapshot.exclude of " + config.ProjectFile
}

var errDirectory = errors.New("a directory")

// maxUntrackedFile keeps large untracked files out of a snapshot.
const maxUntrackedFile = 50 << 20

// TooLargeError lists untracked files over maxUntrackedFile.
type TooLargeError struct{ Paths []string }

func (e *TooLargeError) Error() string {
	return "untracked files too large, exclude them or add them to .gitignore: " + some(e.Paths)
}

var forbiddenSuffixes = []string{
	".jks", ".keystore", ".bks", ".p12", ".pfx", ".p8", ".pem", ".key", ".cer", ".der",
	".mobileprovision", ".provisionprofile", accessSuffix,
}

var forbiddenNames = map[string]bool{
	"key.properties": true, "keystore.properties": true, "signing.properties": true,
}

// forbidden compares in lowercase: macOS and Windows filesystems treat
// Release.JKS and release.jks as the same file.
func forbidden(p string) bool {
	base := strings.ToLower(path.Base(p))
	if forbiddenNames[base] {
		return true
	}
	for _, s := range forbiddenSuffixes {
		if strings.HasSuffix(base, s) {
			return true
		}
	}
	return false
}

func isDotEnv(p string) bool {
	base := strings.ToLower(path.Base(p))
	return strings.HasPrefix(base, ".env") || strings.HasSuffix(base, ".env")
}

// Build lists tracked and untracked non-ignored files under root.
func Build(root string, opts Options) (Manifest, error) {
	opened := make(chan *index, 1)
	go func() { opened <- openIndex(opts.Index, root) }()
	all, tracked, hidden, err := gitFiles(root)
	idx := <-opened
	if err != nil {
		return Manifest{}, err
	}
	if len(hidden) > 0 && opts.Hidden != nil {
		opts.Hidden()
	}
	excluded := make([]func(string) bool, len(opts.Exclude))
	for i, pattern := range opts.Exclude {
		excluded[i] = Pattern(pattern)
		// git lists a submodule without the slash that "libs/core/**" wants.
		if opts.Warn != nil && !slices.ContainsFunc(all, func(p string) bool { return excluded[i](p) || excluded[i](p+"/") }) {
			opts.Warn("%s: snapshot.exclude: %q matches nothing: fix it or remove it", config.ProjectFile, pattern)
		}
	}
	isExcluded := func(p string) bool {
		return slices.ContainsFunc(excluded, func(match func(string) bool) bool { return match(p) })
	}
	// The directories that hold a listed file.
	parents := map[string]bool{}
	for _, p := range all {
		for d := path.Dir(strings.TrimSuffix(p, "/")); d != "." && !parents[d]; d = path.Dir(d) {
			parents[d] = true
		}
	}
	// os.Root refuses any path that leaves root, also through a parent that
	// turned into a symlink after git indexed it.
	dir, err := os.OpenRoot(root)
	if err != nil {
		return Manifest{}, err
	}
	defer dir.Close()

	allowed, err := allowList(dir, opts.Allow, tracked)
	if err != nil {
		return Manifest{}, err
	}

	seen := make(map[string]bool, len(all))
	var m Manifest
	var files, bad, nested, large []string
	for _, p := range all {
		if seen[p] || isExcluded(p) {
			continue
		}
		seen[p] = true
		if forbidden(p) && !allowed[p] {
			bad = append(bad, p)
			continue
		}
		if !tracked[p] && isDotEnv(p) {
			continue
		}
		files = append(files, p)
	}
	records := make(map[string]record, len(files))
	leftOut := 0
	names := clashes{folders: NewFolders(dir), seen: map[FileID]*sameFile{}}
	for i, r := range readAll(dir, files, parents, idx) {
		p := files[i]
		if errors.Is(r.err, errDirectory) {
			// An untracked repository is listed with a trailing slash. A tracked
			// file that became a directory has its files listed one by one.
			name := strings.TrimSuffix(p, "/")
			if !parents[name] && !isExcluded(name) && !isExcluded(name+"/") {
				nested = append(nested, name)
			}
			continue
		}
		if r.err != nil {
			return Manifest{}, r.err
		}
		if !r.ok {
			if hidden[p] == skipWorktree {
				leftOut++
			}
			continue
		}
		if err := names.add(p, r.stamp); err != nil {
			return Manifest{}, err
		}
		if idx.trusts(r.record) {
			records[p] = r.record
		}
		if !tracked[p] && r.Size > maxUntrackedFile {
			large = append(large, p)
			continue
		}
		m.Entries = append(m.Entries, r.Entry)
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return Manifest{}, &ForbiddenError{Paths: bad}
	}
	if len(nested) > 0 {
		sort.Strings(nested)
		return Manifest{}, &NestedError{Paths: nested}
	}
	if len(large) > 0 {
		sort.Strings(large)
		return Manifest{}, &TooLargeError{Paths: large}
	}
	if names.found != nil {
		return Manifest{}, fmt.Errorf("%w: rename one of them, or work on a disk that tells them apart", names.found)
	}
	sort.Slice(m.Entries, func(i, j int) bool { return m.Entries[i].Path < m.Entries[j].Path })
	idx.save(records)
	if leftOut > 0 && opts.Warn != nil {
		opts.Warn("%d files left out of the checkout are not in the copy: git sparse-checkout list shows what is in it", leftOut)
	}
	return m, nil
}

// allowList checks that each path is a tracked file the copy would refuse: a
// line that does nothing would look like a protection lifted.
func allowList(root *os.Root, paths []string, tracked map[string]bool) (map[string]bool, error) {
	allowed := make(map[string]bool, len(paths))
	var errs []error
	for _, p := range paths {
		var why string
		folder := strings.TrimSuffix(p, "/") + "/"
		found := false
		for file := range tracked {
			if strings.HasPrefix(file, folder) && forbidden(file) {
				allowed[file], found = true, true
			}
		}
		if found {
			continue
		}
		if !tracked[p] {
			why = "is not a tracked file: write its exact path from the project root, and add it to git"
		} else if _, err := root.Lstat(filepath.FromSlash(p)); err != nil {
			why = "does not exist: remove the line"
		} else if !forbidden(p) {
			why = "is not refused by the copy: remove the line"
		}
		if why != "" {
			errs = append(errs, fmt.Errorf("%s: snapshot.allow: %q %s", config.ProjectFile, p, why))
		}
		allowed[p] = true
	}
	return allowed, errors.Join(errs...)
}

// LinkEscapes is conservative: `..` is accepted only as a leading component,
// because after a real component it may be crossing another symlink, which
// lexical cleaning cannot see. Backslashes and drive letters would escape once
// the tree lands on a Windows node.
func LinkEscapes(p, link string) bool {
	if path.IsAbs(link) || strings.Contains(link, `\`) || strings.Contains(link, ":") {
		return true
	}
	descended := false
	for _, part := range strings.Split(link, "/") {
		switch part {
		case "", ".":
		case "..":
			if descended {
				return true
			}
		default:
			descended = true
		}
	}
	target := path.Join(path.Dir(p), link)
	return target == ".." || strings.HasPrefix(target, "../")
}

// ErrNoRepository means that the folder is in no git repository.
var ErrNoRepository = errors.New("not in a git repository")

// flag says why git does not tell the changes of a file.
type flag int

const (
	assumeUnchanged flag = iota + 1
	skipWorktree         // also of the files that a sparse checkout leaves out
)

// gitFiles lists tracked and untracked non-ignored files, which are tracked, and
// those of which git hides the changes.
func gitFiles(root string) (files []string, tracked map[string]bool, hidden map[string]flag, err error) {
	cmd := exec.Command("git", "ls-files", "-z", "-v", "-co", "--exclude-standard")
	cmd.Dir = root
	// The copy is of the working tree found from root, also when a hook runs us.
	cmd.Env = append(platform.WithoutGit(cmd.Environ()), "LC_ALL=C") // its messages are read below
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	// Not the message on a .git that points nowhere, which git init does not mend.
	if err != nil && strings.Contains(stderr.String(), "not a git repository (or any") {
		return nil, nil, nil, ErrNoRepository
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("git ls-files in %s: %w: %s", root, err, strings.TrimSpace(stderr.String()))
	}
	tracked, hidden = map[string]bool{}, map[string]flag{}
	for line := range strings.SplitSeq(string(out), "\x00") {
		// A letter for the state, "?" when untracked, and a space. S is for
		// skip-worktree, a small letter for assume-unchanged.
		tag, p, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		files = append(files, p)
		if tag != "?" {
			tracked[p] = true
		}
		switch {
		case strings.EqualFold(tag, "S"):
			hidden[p] = skipWorktree
		case tag != strings.ToUpper(tag):
			hidden[p] = assumeUnchanged
		}
	}
	return files, tracked, hidden, nil
}

// ID is the SHA-256 of the canonical manifest.
func (m Manifest) ID() string {
	b, err := json.Marshal(m)
	if err != nil {
		panic(err) // Entry holds only strings and numbers
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
