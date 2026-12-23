package snapshot

import (
	"path"
	"strings"

	"github.com/lorexoff/stormo/internal/report"
)

// Pattern tells whether a path of the project matches pattern, written as in
// snapshot.exclude, or lies in a folder that does.
func Pattern(pattern string) func(p string) bool {
	re := report.Glob(strings.TrimSuffix(strings.TrimPrefix(pattern, "./"), "/"))
	return func(p string) bool {
		for ; p != "."; p = path.Dir(p) {
			if re.MatchString(p) {
				return true
			}
		}
		return false
	}
}
