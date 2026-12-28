package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T) (*Project, *Services) {
	t.Helper()
	p, s, err := Load("testdata/example")
	if err != nil {
		t.Fatal(err)
	}
	return p, s
}

func touch(t *testing.T, root, rel string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func errorsContain(errs []error, want string) bool {
	for _, err := range errs {
		if strings.Contains(err.Error(), want) {
			return true
		}
	}
	return false
}

func TestFindRootFromSubdir(t *testing.T) {
	root := t.TempDir()
	touch(t, root, "stormo.yaml")
	touch(t, root, "a/b/file")
	got, err := FindRoot(filepath.Join(root, "a", "b"))
	if err != nil || got != root {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestFindRootOutsideProject(t *testing.T) {
	if _, err := FindRoot(t.TempDir()); !errors.Is(err, ErrNoProject) || !strings.Contains(err.Error(), "stormo init --write") {
		t.Fatalf("got %v", err)
	}
}

func TestLoadParsesExample(t *testing.T) {
	p, s := load(t)
	if p.Name != "example" || p.Setup != "pnpm install --frozen-lockfile" {
		t.Fatalf("project: %+v", p)
	}
	job := p.Jobs["test"]
	if job.Setup != "pnpm db:migrate" || job.Timeout != 30*time.Minute {
		t.Fatalf("job: %+v", job)
	}
	if job.Suite == nil || job.Suite.Type != "pnpm-packages" || len(job.Suite.Filter) != 4 {
		t.Fatalf("suite: %+v", job.Suite)
	}
	if job.Env["TZ"] != "UTC" || job.CacheDirs[0] != "node_modules" {
		t.Fatalf("job: %+v", job)
	}
	if p.Jobs["install-app"].Retry != "never" {
		t.Fatal("flags not parsed")
	}
	if p.Jobs["install-app"].Needs.Location != "local" {
		t.Fatal("needs not parsed")
	}
	if s.Compose != "stormo.services.yml" || s.Provides["postgres"][0] != "DATABASE_URL" {
		t.Fatalf("services: %+v", s)
	}
}

func TestDefaultsWeightHeavy(t *testing.T) {
	p, _ := load(t)
	if p.Jobs["test"].Weight != "heavy" || p.Jobs["lint"].Weight != "light" {
		t.Fatal("wrong weight defaults")
	}
}

func TestValidateAcceptsExample(t *testing.T) {
	p, s := load(t)
	if errs := Validate(p, s, t.TempDir()); len(errs) != 0 {
		t.Fatalf("%v", errs)
	}
}

func TestValidateRejectsJobWithRunAndSuite(t *testing.T) {
	p, s := load(t)
	j := p.Jobs["test"]
	j.Run = "pnpm test"
	p.Jobs["test"] = j
	if !errorsContain(Validate(p, s, t.TempDir()), "both") {
		t.Fatal("run and suite accepted together")
	}
}

func TestValidateRejectsJobWithoutCommand(t *testing.T) {
	p, s := load(t)
	p.Jobs["empty"] = Job{Weight: "heavy"}
	if !errorsContain(Validate(p, s, t.TempDir()), "empty") {
		t.Fatal("job without command accepted")
	}
}

func TestValidateRejectsUnknownService(t *testing.T) {
	p, s := load(t)
	j := p.Jobs["lint"]
	j.Needs.Services = []string{"mysql"}
	p.Jobs["lint"] = j
	if !errorsContain(Validate(p, s, t.TempDir()), "mysql") {
		t.Fatal("unknown service accepted")
	}
}

func TestValidateRejectsMissingServiceVariable(t *testing.T) {
	p, s := load(t)
	delete(p.Jobs["test"].Env, "S3_ENDPOINT")
	if !errorsContain(Validate(p, s, t.TempDir()), "S3_ENDPOINT") {
		t.Fatal("missing service variable accepted")
	}
}

func TestValidateRejectsUnknownTemplate(t *testing.T) {
	p, s := load(t)
	p.Jobs["lint"].Env["X"] = "{{redis.port}}"
	j := p.Jobs["lint"]
	if j.Env == nil {
		t.Fatal("env map missing")
	}
	if !errorsContain(Validate(p, s, t.TempDir()), "redis") {
		t.Fatal("template of undeclared service accepted")
	}
}

func TestValidateFindsPackageOutsideSuiteFilter(t *testing.T) {
	p, s := load(t)
	j := p.Jobs["test"]
	j.Suite.Filter = []string{"./libs/**", "./apps/*", "./tools/*"}
	p.Jobs["test"] = j
	root := t.TempDir()
	touch(t, root, "apps/frontend/web/package.json")
	touch(t, root, "apps/frontend/web/test/a.test.js")
	touch(t, root, "apps/api/package.json")
	touch(t, root, "apps/api/test/b.test.ts")
	errs := Validate(p, s, root)
	if !errorsContain(errs, "apps/frontend/web") {
		t.Fatalf("package outside filter not found: %v", errs)
	}
	if errorsContain(errs, "apps/api") {
		t.Fatalf("package inside filter reported: %v", errs)
	}
}

func TestValidateAcceptsPackageInNoTests(t *testing.T) {
	p, s := load(t)
	j := p.Jobs["test"]
	j.Suite.Filter = []string{"./apps/*"}
	j.Suite.NoTests = []string{"tools/ops"}
	p.Jobs["test"] = j
	root := t.TempDir()
	touch(t, root, "tools/ops/package.json")
	touch(t, root, "tools/ops/a.test.ts")
	if errs := Validate(p, s, root); len(errs) != 0 {
		t.Fatalf("%v", errs)
	}
}

func TestValidateIgnoresNodeModules(t *testing.T) {
	p, s := load(t)
	root := t.TempDir()
	touch(t, root, "node_modules/x/package.json")
	touch(t, root, "node_modules/x/a.test.js")
	if errs := Validate(p, s, root); len(errs) != 0 {
		t.Fatalf("%v", errs)
	}
}

func TestMatchFilterFollowsPnpm(t *testing.T) {
	cases := []struct {
		filter, dir string
		want        bool
	}{
		{"./apps/*", "apps/api", true},
		{"./apps/*", "apps/frontend/web", false},
		{"./libs/**", "libs/modules/auth", true},
		{"./apps/frontend/web", "apps/frontend/web", true},
		{"./tools/*", "apps/api", false},
	}
	for _, c := range cases {
		if got := MatchFilter(c.filter, c.dir); got != c.want {
			t.Errorf("%s vs %s: got %v", c.filter, c.dir, got)
		}
	}
}

func TestValidNames(t *testing.T) {
	bad := []string{"../../escape", "A", "", strings.Repeat("a", 64)}
	for _, name := range bad {
		if ValidName(name) {
			t.Errorf("%q accepted", name)
		}
		if !errorsContain(Validate(&Project{Name: name}, &Services{}, t.TempDir()), "invalid project name") {
			t.Errorf("project %q accepted", name)
		}
		p := &Project{Name: "example", Jobs: map[string]Job{name: {Run: "true", Weight: WeightHeavy}}}
		if !errorsContain(Validate(p, &Services{}, t.TempDir()), "invalid job name") {
			t.Errorf("job %q accepted", name)
		}
	}
	for _, name := range []string{"my-app.v2", strings.Repeat("a", 63)} {
		p := &Project{Name: name, Jobs: map[string]Job{name: {Run: "true", Weight: WeightHeavy}}}
		if errs := Validate(p, &Services{}, t.TempDir()); !ValidName(name) || len(errs) != 0 {
			t.Errorf("%q rejected: %v", name, errs)
		}
	}
}

func TestCommandNames(t *testing.T) {
	for name, want := range map[string]bool{
		"psql": true, "x86_64-linux-gnu-g++": true, "_x": true, "python3.12": true, strings.Repeat("a", 64): true,
		"": false, "../x": false, "/bin/sh": false, "-x": false, ".x": false, "+x": false, "a b": false, "a\n": false, "é": false,
		strings.Repeat("a", 65): false,
	} {
		if ValidCommand(name) != want {
			t.Errorf("%q: want %v", name, want)
		}
	}
}
