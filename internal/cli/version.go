package cli

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// versionInfo is what "version --json" prints.
type versionInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit,omitempty"` // unknown without a checkout, as with "go install"
	Modified  bool   `json:"modified"`         // built from a checkout with changes
	Protocol  int    `json:"protocol"`
	GoVersion string `json:"go_version"`
	Platform  string `json:"platform"`
}

// versionOf takes the version linked in, if any, and what the Go command wrote
// in the binary, which can be nil.
func versionOf(linked string, info *debug.BuildInfo) versionInfo {
	v := versionInfo{Version: linked, Protocol: api.Protocol, GoVersion: runtime.Version(),
		Platform: runtime.GOOS + "/" + runtime.GOARCH}
	if info != nil {
		if v.Version == "" {
			v.Version = info.Main.Version
		}
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				v.Commit = s.Value
			case "vcs.modified":
				v.Modified = s.Value == "true"
			}
		}
	}
	if v.Version == "" {
		v.Version = "(devel)"
	}
	return v
}

// release is the version that this program tells the others.
func (a *App) release() string {
	info, _ := debug.ReadBuildInfo()
	return versionOf(a.Version, info).Version
}

func (a *App) version(_ context.Context, name string, args []string) int {
	fs := flags(name)
	fs.BoolVar(&a.json, "json", a.json, "")
	if _, code, done := a.parse(fs, args, 0); done {
		return code
	}
	info, _ := debug.ReadBuildInfo()
	v := versionOf(a.Version, info)
	if a.json {
		a.writeJSON(v)
	} else {
		_, _ = fmt.Fprintln(a.Stdout, "stormo", v.Version)
	}
	return model.ExitOK
}
