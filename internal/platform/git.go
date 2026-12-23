package platform

import (
	"slices"
	"strings"
)

// WithoutGit drops the GIT_* variables from env. A hook sets them, and they
// would point git at its repository and index instead of those of the folder.
func WithoutGit(env []string) []string {
	return slices.DeleteFunc(env, func(v string) bool { return strings.HasPrefix(v, "GIT_") })
}
