package cli

import (
	"encoding/json"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// A binary of "go install module@version" has no record of the repository, one
// built in a checkout has it, and a release has also its version linked in.
func TestVersionFromBuildInfo(t *testing.T) {
	built := func(version string, settings ...debug.BuildSetting) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: version}, Settings: settings}
	}
	commit := debug.BuildSetting{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"}
	clean := debug.BuildSetting{Key: "vcs.modified", Value: "false"}
	dirty := debug.BuildSetting{Key: "vcs.modified", Value: "true"}
	for name, c := range map[string]struct {
		linked        string
		info          *debug.BuildInfo
		version, hash string
		modified      bool
	}{
		"go install": {info: built("v0.1.0"), version: "v0.1.0"},
		"release":    {linked: "v0.1.0", info: built("v0.1.0", commit, clean), version: "v0.1.0", hash: commit.Value},
		"changed":    {info: built("(devel)", commit, dirty), version: "(devel)", hash: commit.Value, modified: true},
		"nothing":    {version: "(devel)"},
	} {
		want := versionInfo{Version: c.version, Commit: c.hash, Modified: c.modified, Protocol: api.Protocol,
			GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH}
		if got := versionOf(c.linked, c.info); got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
}

// The text form is TestVersion.
func TestVersionJSON(t *testing.T) {
	l := newLocal(t)
	l.app.Version = "v9.9.9"
	l.want(model.ExitOK, "version", "--json")
	var v versionInfo
	if err := json.Unmarshal([]byte(l.out.String()), &v); err != nil {
		t.Fatalf("%v: %s", err, l.out.String())
	}
	if v.Version != "v9.9.9" || v.Protocol != api.Protocol {
		t.Errorf("%+v", v)
	}
}
