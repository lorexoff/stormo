package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// ValidHash reports whether s is a lowercase SHA-256. Hashes come from the
// network and end up in file paths.
func ValidHash(s string) bool {
	if len(s) != hex.EncodedLen(sha256.Size) {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// maxPath is what the systems take. Whoever reads a manifest entry by entry holds
// no more than this of a stranger's text.
const maxPath = 4096

// Validate rejects a manifest that cannot be safely stored or written out:
// it comes from a client and is trusted in nothing.
func (m Manifest) Validate() error {
	seen := make(map[string]bool, len(m.Entries))
	parents := map[string]bool{}
	for _, e := range m.Entries {
		// JSON would silently rewrite the bytes, changing the path and the ID.
		if !utf8.ValidString(e.Path) || !utf8.ValidString(e.Link) {
			return fmt.Errorf("manifest path not UTF-8: %q", e.Path)
		}
		if len(e.Path) > maxPath || len(e.Link) > maxPath || len(e.SHA256) > hex.EncodedLen(sha256.Size) {
			return fmt.Errorf("manifest entry too long: %.100q", e.Path)
		}
		if e.Size < 0 {
			return fmt.Errorf("manifest size negative: %s", e.Path)
		}
		// "." is local and clean, but it is the workspace itself.
		if e.Path == "." || !filepath.IsLocal(filepath.FromSlash(e.Path)) {
			return fmt.Errorf("manifest path outside workspace: %s", e.Path)
		}
		if e.Link != "" && LinkEscapes(e.Path, e.Link) {
			return fmt.Errorf("manifest link outside workspace: %s", e.Path)
		}
		// Git never lists one: it would be a repository of a stranger in the job.
		if slices.ContainsFunc(strings.Split(e.Path, "/"), func(part string) bool { return strings.EqualFold(part, ".git") }) {
			return fmt.Errorf("manifest path inside a .git: %s", e.Path)
		}
		if path.Clean(e.Path) != e.Path {
			return fmt.Errorf("manifest path not clean: %s", e.Path)
		}
		if seen[e.Path] {
			return fmt.Errorf("manifest path repeated: %s", e.Path)
		}
		if e.Link == "" && !ValidHash(e.SHA256) {
			return fmt.Errorf("manifest hash invalid: %s", e.Path)
		}
		seen[e.Path] = true
		for dir := path.Dir(e.Path); dir != "."; dir = path.Dir(dir) {
			parents[dir] = true
		}
	}
	// An entry under a link would land wherever the link points, which the
	// checks above did not look at.
	for _, e := range m.Entries {
		if parents[e.Path] {
			return fmt.Errorf("manifest entry is also a directory: %s", e.Path)
		}
	}
	return nil
}
