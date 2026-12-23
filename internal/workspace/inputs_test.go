package workspace

import "testing"

// A setup is repeated when a file it reads changes.
func TestSetupRepeatsWhenAFileItReadsChanges(t *testing.T) {
	for name, c := range map[string]struct{ command, file string }{
		"requirements":   {"pip install -r requirements-dev.txt", "requirements-dev.txt"},
		"requirements*":  {"make deps", "api/requirements-test.txt"},
		"script":         {"./scripts/setup.sh", "scripts/setup.sh"},
		"after cd":       {"cd apps/web && sh setup.sh", "apps/web/setup.sh"},
		"quoted, two cd": {"cd 'apps' && cd web; node --require=./hook.js x", "apps/web/hook.js"},
		"back to root":   {"cd web && make; cd ../api && sh build.sh", "api/build.sh"},
		"redirect":       {"psql<schema.sql", "schema.sql"},
		"npm":            {"npm ci", "npm-shrinkwrap.json"},
		"mix":            {"mix deps.get", "mix.lock"},
		"pods":           {"pod install", "ios/Podfile.lock"},
		"pdm":            {"pdm sync", "pdm.lock"},
		"go work":        {"go mod download", "go.work.sum"},
	} {
		w, s := open(t), source{}
		setup := Setup{Command: c.command, Manifest: manifest(s.entry(c.file, "v1"), s.entry("main.go", "1"))}
		finish(t, w, setup)
		setup.Manifest = manifest(s.entry(c.file, "v1"), s.entry("main.go", "2"))
		if !w.SetupDone(setup) {
			t.Errorf("%s: repeated for a file it does not read", name)
		}
		setup.Manifest = manifest(s.entry(c.file, "v2"), s.entry("main.go", "2"))
		if w.SetupDone(setup) {
			t.Errorf("%s: change of %s ignored", name, c.file)
		}
	}
}
