package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidName reports whether s can name a project or a job. Names become path
// elements on every node.
func ValidName(s string) bool { return validName.MatchString(s) }

var secretName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// ValidSecretName reports whether s can name a secret, which becomes an
// environment variable.
func ValidSecretName(s string) bool { return secretName.MatchString(s) }

// version is what the scheduler can compare: "*", a version, which is met by
// every version that begins with its components, or ">=" and one.
var version = regexp.MustCompile(`^\s*(\*|(>=\s*)?v?\d+(\.\d+)*([-+]?[A-Za-z][0-9A-Za-z.+-]*)?)\s*$`)

// Tools are the names in needs.tools whose version a node finds by itself. Any other
// is a command, that a node only looks for in the PATH.
var Tools = []string{"android-sdk", "bun", "cargo", "deno", "docker", "dotnet", "flutter", "go", "gradle",
	"java", "maven", "node", "php", "pnpm", "python", "ruby", "rust", "xcode"}

// MaxCommands is how many commands one job can ask for.
const MaxCommands = 64

var command = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]{0,63}$`)

// ValidCommand reports whether s can name a command: never a path, nor an option.
func ValidCommand(s string) bool { return command.MatchString(s) }

// secretNames reports the entries that cannot name a variable.
func secretNames(where string, names []string) []error {
	var errs []error
	for _, name := range names {
		if !ValidSecretName(name) {
			// Without what follows a "=": it could be the secret itself.
			name, _, _ = strings.Cut(name, "=")
			errs = append(errs, fmt.Errorf("%s: invalid secret name %q: write the name of the variable, [A-Z_][A-Z0-9_]*, without its value", where, name))
		}
	}
	return errs
}

// withoutRun tells a setup block that only says what a command would get.
func withoutRun(s Setup) bool { return s.Run == "" && len(s.Secrets)+len(s.Inputs) > 0 }

// inside reports whether pattern is a path that cannot leave the project.
func inside(pattern string) bool {
	return pattern != "" && !path.IsAbs(pattern) && !strings.Contains(pattern, `\`) &&
		!slices.Contains(strings.Split(pattern, "/"), "..")
}

var template = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_-]+)\.[a-zA-Z0-9_-]+\s*\}\}`)

var skipDirs = map[string]bool{"node_modules": true, ".git": true, "dist": true, "build": true, ".dart_tool": true}

// Validate returns every problem found, so one run fixes them all.
func Validate(p *Project, s *Services, root string) []error {
	var errs []error
	if !ValidName(p.Name) {
		errs = append(errs, fmt.Errorf("%s: invalid project name %q", ProjectFile, p.Name))
	}
	for _, pattern := range p.Snapshot.Exclude {
		if !inside(pattern) {
			errs = append(errs, fmt.Errorf("%s: snapshot.exclude: %q is not a path inside the project", ProjectFile, pattern))
		}
	}
	errs = append(errs, secretNames(ProjectFile+": setup", p.SetupSecrets)...)
	if withoutRun(p.RawSetup) {
		errs = append(errs, fmt.Errorf("%s: setup has no run, so it does nothing: write setup.run or remove setup", ProjectFile))
	}
	for _, pattern := range p.SetupInputs {
		if !inside(pattern) {
			errs = append(errs, fmt.Errorf("%s: setup.inputs: %q is not a path inside the project", ProjectFile, pattern))
		}
	}
	caches := slices.Clone(p.CacheDirs)
	for _, j := range p.Jobs {
		caches = append(caches, j.CacheDirs...)
	}
	slices.Sort(caches)
	for _, dir := range slices.Compact(caches) {
		if dir == "." || !inside(dir) || strings.Contains(dir, "*") {
			errs = append(errs, fmt.Errorf("%s: cache_dirs: %q never matches: write a folder inside the project, "+
				"such as \"apps/web/.venv\", or a name without a slash, such as \"node_modules\", which matches at any depth", ProjectFile, dir))
		}
	}
	names := make([]string, 0, len(p.Jobs))
	for name := range p.Jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !ValidName(name) {
			errs = append(errs, fmt.Errorf("%s: invalid job name %q", ProjectFile, name))
		}
		errs = append(errs, validateJob(name, p.Jobs[name], s, root)...)
		parts, _ := Parts(name, p.Jobs[name])
		for _, part := range parts {
			if _, taken := p.Jobs[part]; taken {
				errs = append(errs, fmt.Errorf("job %s: a part of it is named %s, as another job is: rename that job", name, part))
			}
		}
	}
	return errs
}

func validateJob(name string, j Job, s *Services, root string) []error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("job %s: "+format, append([]any{name}, args...)...))
	}
	if withoutRun(j.RawSetup) {
		fail("setup has no run, so it does nothing: write setup.run or remove setup")
	}
	if j.Timeout < 0 {
		fail("timeout %s is negative: write how long the job may take, such as 30m, or leave it out", j.Timeout)
	}
	if j.Cwd != "" && !inside(j.Cwd) {
		fail("cwd: %q is not a folder inside the project: write it relative to the project root", j.Cwd)
	}
	for _, pattern := range j.Artifacts {
		if !inside(pattern) {
			fail("artifacts: %q is not a path inside the project: write it relative to the project root", pattern)
		}
	}
	switch {
	case j.Run != "" && j.Suite != nil:
		fail("sets both run and suite")
	case j.Run == "" && j.Suite == nil:
		fail("needs run or suite")
	}
	if j.Weight != WeightHeavy && j.Weight != WeightLight {
		fail("unknown weight %q", j.Weight)
	}
	if j.Retry != "" && j.Retry != RetryNever {
		fail("unknown retry %q", j.Retry)
	}
	if j.Needs.Location != "" && j.Needs.Location != LocationLocal {
		fail("unknown location %q: leave it out or use %s", j.Needs.Location, LocationLocal)
	}
	errs = append(errs, secretNames("job "+name, j.Secrets)...)
	errs = append(errs, secretNames("job "+name+": setup", j.SetupSecrets)...)
	if len(j.RawSetup.Inputs) > 0 {
		fail("setup.inputs belongs to the project setup, the only one that can be skipped: move it or remove it")
	}
	for _, tool := range slices.Sorted(maps.Keys(j.Needs.Tools)) {
		if want := j.Needs.Tools[tool]; !version.MatchString(want) {
			fail("cannot read the version %q of %s: write \"*\", a version such as \"24\", or \">=24\"", want, tool)
		}
	}
	for _, svc := range j.Needs.Services {
		if !slices.Contains(s.Names, svc) {
			fail("unknown service %s", svc)
			continue
		}
		for _, v := range s.Provides[svc] {
			if _, ok := j.Env[v]; !ok {
				fail("service %s requires env %s", svc, v)
			}
		}
	}
	for key, value := range j.Env {
		for _, m := range template.FindAllStringSubmatch(value, -1) {
			if !slices.Contains(j.Needs.Services, m[1]) {
				fail("env %s uses service %s, which the job does not need", key, m[1])
			}
		}
	}
	ofJob := Job{Secrets: j.Secrets, SetupSecrets: j.SetupSecrets} // the setup of the project does not get env
	for _, secret := range ofJob.SecretNames() {
		if _, ok := j.Env[secret]; ok {
			fail("%s is in both env and secrets: keep it in one of them", secret)
		}
	}
	if j.Suite != nil {
		validateSuite(j.Suite, root, fail)
	}
	if j.Shards != nil {
		validateShards(name, j, fail)
	}
	return errs
}

func validateSuite(s *Suite, root string, fail func(string, ...any)) {
	switch s.Type {
	case SuiteJUnit:
		if s.Run == "" {
			fail("junit suite without a command: write suite.run, the command that runs the tests")
		}
		if len(s.Reports) == 0 {
			fail(`junit suite without reports: write suite.reports, such as ["reports/*.xml"]`)
		}
		for _, pattern := range s.Reports {
			if !inside(pattern) {
				fail("suite.reports: %q is not a path inside the project: write it relative to the project root", pattern)
			}
		}
		if s.Rerun != "" {
			if err := checkRerun(s.Rerun); err != nil {
				fail("suite.rerun: %v", err)
			}
		}
		if len(s.Filter) > 0 || len(s.NoTests) > 0 {
			fail("filter and no_tests belong to pnpm-packages: remove them and select the tests in suite.run")
		}
		for _, r := range s.RequireExecuted {
			switch {
			case r.Field == "":
				fail("require_executed: %q needs a field with junit: write { field: file, match: %q }, or classname, suite or name", r.Match, r.Match)
			case !slices.Contains([]string{"file", "classname", "suite", "name"}, r.Field):
				fail("require_executed: unknown field %q: write file, classname, suite or name", r.Field)
			case r.Match == "":
				fail("require_executed: field %s without a pattern: write match", r.Field)
			}
		}
	case SuitePnpm:
		if s.Run != "" || len(s.Reports) > 0 {
			fail("run and reports belong to junit: remove them, or write type: junit")
		}
		if s.Rerun != "" {
			fail("rerun belongs to junit: remove it, pnpm-packages already knows how to run only some files")
		}
		for _, r := range s.RequireExecuted {
			switch {
			case r.Field != "":
				fail("require_executed: pnpm-packages matches file paths: write %q, without a field", r.Match)
			case r.Match == "":
				fail("require_executed: empty pattern: write a file path, such as \"**/test/integration/**\"")
			}
		}
		outside, err := packagesOutside(root, s)
		if err != nil {
			fail("%v", err)
		}
		for _, dir := range outside {
			fail("package %s has tests but is outside suite.filter", dir)
		}
	default:
		fail("unknown suite type %q: write junit or pnpm-packages", s.Type)
	}
}

var rerunPlace = regexp.MustCompile(`^\{\{(files|names|regex)\}\}`)

// checkRerun wants each placeholder outside quotes, where the names that take
// its place are words that the shell does not read. A here-document has no such
// place.
func checkRerun(script string) error {
	quote, found := byte(0), false
	for i := 0; i < len(script); i++ {
		if place := rerunPlace.FindString(script[i:]); place != "" {
			if quote != 0 || i > 0 && script[i-1] == '\\' {
				return fmt.Errorf("%s is inside quotes: write it outside, stormo quotes what it stands for", place)
			}
			found = true
			i += len(place) - 1
			continue
		}
		switch c := script[i]; {
		case c == '\\' && quote != '\'':
			if rerunPlace.MatchString(script[i+1:]) {
				continue
			}
			i++
		case quote == 0 && strings.IndexByte("'\"`", c) >= 0:
			quote = c
		case c == quote:
			quote = 0
		}
	}
	switch {
	case !found:
		return errors.New("write {{files}}, {{names}} or {{regex}} where the command takes the tests to run, or it would run them all")
	case strings.Contains(script, "<<"):
		return errors.New("write it without <<, which would read the names of the tests as text of a script")
	}
	return nil
}

// MatchFilter applies pnpm's semantics: `*` is one path segment, a trailing
// `/**` any depth. So ./apps/* does not reach apps/frontend/web.
func MatchFilter(filter, dir string) bool {
	filter = strings.TrimPrefix(filter, "./")
	if prefix, ok := strings.CutSuffix(filter, "/**"); ok {
		return dir == prefix || strings.HasPrefix(dir, prefix+"/")
	}
	ok, err := path.Match(filter, dir)
	return err == nil && ok
}

// InSuite reports whether the package at dir belongs to the suite.
func InSuite(s *Suite, dir string) bool {
	for _, f := range s.Filter {
		if MatchFilter(f, dir) {
			return true
		}
	}
	return false
}

// TestPackages returns the repo-relative dirs of packages that own test files.
func TestPackages(root string) ([]string, error) {
	found := map[string]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !isTestFile(d.Name()) {
			return nil
		}
		if dir, ok := owningPackage(root, filepath.Dir(p)); ok {
			found[dir] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	dirs := make([]string, 0, len(found))
	for dir := range found {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return dirs, nil
}

func isTestFile(name string) bool {
	return strings.Contains(name, ".test.") || strings.Contains(name, ".spec.")
}

func owningPackage(root, dir string) (string, bool) {
	for {
		if _, err := os.Stat(filepath.Join(dir, "package.json")); err == nil {
			rel, err := filepath.Rel(root, dir)
			return filepath.ToSlash(rel), err == nil
		}
		if dir == root {
			return "", false
		}
		dir = filepath.Dir(dir)
	}
}

func packagesOutside(root string, s *Suite) ([]string, error) {
	dirs, err := TestPackages(root)
	if err != nil {
		return nil, err
	}
	var outside []string
	for _, dir := range dirs {
		if !InSuite(s, dir) && !slices.Contains(s.NoTests, dir) {
			outside = append(outside, dir)
		}
	}
	return outside, nil
}
