package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/report"
)

// proposal is the job proposed for one language of one folder.
type proposal struct {
	kind, dir  string // dir is "." or a folder of the first level
	setup, run string
	report     string // relative to dir: empty for a plain run
	// rerun repeats only some tests. Only for runners whose report surely has what
	// the placeholder stands for, and that take it as it is.
	rerun string
	tools []string
	env   string // one variable, "NAME: value"
	cache []string
	note  []string // comment lines
	// filter makes a pnpm-packages suite instead of a command.
	filter  []string
	atLeast map[string]string // the version of a tool, when any will not do
}

// folder reads one folder of the project. It only reads files: no tool of the
// project runs or has to be installed.
type folder struct {
	root *os.Root
	dir  string
}

func (f folder) read(name string) string {
	b, _ := f.root.ReadFile(path.Join(f.dir, name)) // missing reads as empty
	return string(b)
}

func (f folder) has(names ...string) bool {
	return slices.ContainsFunc(names, func(name string) bool {
		_, err := f.root.Stat(path.Join(f.dir, name))
		return err == nil
	})
}

func (f folder) files() []fs.DirEntry {
	entries, _ := fs.ReadDir(f.root.FS(), f.dir)
	return entries
}

var makeTest = regexp.MustCompile(`(?m)^test[ \t]*:([^=:]|:[^=]|$)`)

const junitReport = "reports/junit.xml"

// detect returns the jobs of a folder, and why something got none. top is the
// root of the project, whose package manager its folders share.
func (f folder) detect(top folder) (out []proposal, notes []string) {
	add := func(p proposal) {
		p.dir = f.dir
		out = append(out, p)
	}
	if f.has("go.mod") {
		p := proposal{kind: "go", run: "go test ./...", tools: []string{"go"},
			note: []string{"For report checks: go get -tool gotest.tools/gotestsum@latest, then stormo init again."}}
		if strings.Contains(f.read("go.mod"), "gotest.tools/gotestsum") && toolDirective.MatchString(f.read("go.mod")) {
			p.run, p.report, p.note = "go tool gotestsum --junitfile junit.xml ./...", "junit.xml", nil
			p.rerun = "go tool gotestsum --junitfile junit.xml -- -run {{regex}} ./..."
		}
		add(p)
	}
	if f.has("package.json") {
		if p, why := f.node(top); why != "" {
			notes = append(notes, why)
		} else {
			add(p)
		}
	}
	if p, ok, why := f.python(); ok {
		add(p)
	} else if why != "" {
		notes = append(notes, why)
	}
	if f.has("Cargo.toml") {
		add(proposal{kind: "rust", run: "cargo test", tools: []string{"rust", "cargo"}, cache: []string{"target"},
			note: []string{"For report checks: install cargo-nextest and enable its JUnit report."}})
	}
	if strings.Contains(f.read("pubspec.yaml"), "sdk: flutter") {
		add(proposal{kind: "flutter", setup: "flutter pub get", run: "flutter test", tools: []string{"flutter"},
			note: []string{"For report checks: add junitreport to dev_dependencies and convert the output of flutter test --machine."}})
	}
	if f.has("build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts") {
		p := proposal{kind: "gradle", run: "gradle test", report: "**/build/test-results/**/*.xml", tools: []string{"java", "gradle"}}
		if f.has("gradlew") {
			p.run, p.tools = "./gradlew test", []string{"java"}
		}
		add(p)
	}
	if f.has("pom.xml") {
		p := proposal{kind: "maven", run: "mvn -B test", report: "**/target/surefire-reports/TEST-*.xml", tools: []string{"java", "maven"}}
		if f.has("mvnw") {
			p.run, p.tools = "./mvnw -B test", []string{"java"}
		}
		add(p)
	}
	if f.has("composer.json") {
		if p, ok := f.php(); ok {
			add(p)
		} else {
			notes = append(notes, path.Join(f.dir, "composer.json")+" has no test script and no phpunit: add one")
		}
	}
	if f.has("Gemfile") {
		add(f.ruby())
	}
	if slices.ContainsFunc(f.files(), func(e fs.DirEntry) bool {
		return slices.Contains([]string{".sln", ".slnx", ".csproj", ".fsproj"}, path.Ext(e.Name()))
	}) {
		add(proposal{kind: "dotnet", run: "dotnet test", tools: []string{"dotnet"},
			note: []string{"For report checks: add the package JunitXml.TestLogger to the test projects."}})
	}

	if !slices.ContainsFunc([]string{"GNUmakefile", "makefile", "Makefile"}, func(name string) bool { return makeTest.MatchString(f.read(name)) }) {
		return out, notes
	}
	// Reports are worth more than the command the project names: they show
	// which tests ran.
	if slices.ContainsFunc(out, func(p proposal) bool { return p.report != "" || p.filter != nil }) {
		return out, append(notes, path.Join(f.dir, "Makefile")+" has a test target: `make test` is not proposed, "+
			"the command below has reports that show which tests ran")
	}
	m := proposal{kind: "make", dir: f.dir, run: "make test", note: []string{"Stormo cannot tell whether tests ran with make test."}}
	var setups []string
	for _, p := range out {
		m.note = append(m.note, p.note...)
		m.tools = append(m.tools, p.tools...)
		m.cache = append(m.cache, p.cache...)
		if p.setup != "" {
			setups = append(setups, p.setup)
		}
		if p.env != "" {
			m.env = p.env
		}
	}
	m.setup = strings.Join(setups, " && ")
	return []proposal{m}, nil
}

var toolDirective = regexp.MustCompile(`(?m)^(tool[ \t]|tool \()`)

var vitestScript = regexp.MustCompile(`^vitest( run)?$`)

// manager is the package manager the files of a folder name, and whether there
// is a lock file.
func (f folder) manager(declared string) (string, bool) {
	name, _, _ := strings.Cut(declared, "@")
	for _, l := range []struct{ file, manager string }{
		{"pnpm-lock.yaml", "pnpm"}, {"yarn.lock", "yarn"}, {"bun.lock", "bun"}, {"bun.lockb", "bun"}, {"package-lock.json", "npm"},
	} {
		if (name == "" || name == l.manager) && f.has(l.file) {
			return l.manager, true
		}
	}
	if slices.Contains([]string{"npm", "pnpm", "yarn", "bun"}, name) {
		return name, false
	}
	return "", false
}

func (f folder) node(top folder) (proposal, string) {
	var pkg struct {
		Scripts        map[string]any `json:"scripts"`
		PackageManager string         `json:"packageManager"`
	}
	file := path.Join(f.dir, "package.json")
	if err := json.Unmarshal([]byte(f.read("package.json")), &pkg); err != nil {
		return proposal{}, file + " is not valid JSON"
	}
	script, _ := pkg.Scripts["test"].(string)
	if script == "" || strings.Contains(script, "no test specified") {
		if f.dir == top.dir && f.has("pnpm-workspace.yaml") {
			return f.pnpmSuite()
		}
		return proposal{}, file + " has no test script: add one"
	}
	pm, locked := f.manager(pkg.PackageManager)
	shared := false // installed from the root, as a workspace
	if pm == "" && f.dir != top.dir {
		pm, locked = top.manager("")
		// A lock file at the root may be there for the tooling alone.
		shared = pm != "" && top.workspace()
		locked = locked && shared
	}
	if pm == "" {
		pm = "npm"
	}
	p := proposal{kind: "node", run: pm + " test", tools: []string{"node"}, setup: pm + " install"}
	switch pm {
	case "bun":
		p.run = "bun run test" // "bun test" is another thing: the runner of bun
		p.tools = []string{"bun"}
	case "pnpm":
		p.run = "pnpm run test" // "pnpm test" reads --reporter as its own
		p.tools = []string{"node", "pnpm"}
	}
	if locked {
		p.setup = map[string]string{"npm": "npm ci", "pnpm": "pnpm install --frozen-lockfile",
			"yarn": "yarn install --frozen-lockfile", "bun": "bun install --frozen-lockfile"}[pm]
	}
	p.cache = []string{"node_modules"}
	if shared {
		p.cache = []string{"node_modules", "/node_modules"} // the second is at the root
	}

	args := ""
	switch {
	case vitestScript.MatchString(script):
		args = "--reporter=default --reporter=junit --outputFile.junit=" + junitReport
	case script == "bun test":
		args = "--reporter=junit --reporter-outfile=" + junitReport
	default:
		p.note = []string{"For report checks: write a suite whose command writes JUnit XML. node --test: --test-reporter=junit.",
			"jest: jest-junit with JEST_JUNIT_ADD_FILE_ATTRIBUTE=true. mocha: mocha-junit-reporter with includePending=true."}
		return p, ""
	}
	if pm == "npm" {
		args = "-- " + args
	}
	p.run, p.report = p.run+" "+args, junitReport
	if script == "bun test" { // the script needs bun, which does not make the folder
		p.run = "mkdir -p " + path.Dir(junitReport) + " && " + p.run
		if pm != "bun" {
			p.tools = append(p.tools, "bun")
		}
	}
	p.rerun = p.run + " {{files}}"
	return p, ""
}

// workspace tells whether an install at this folder installs those below.
func (f folder) workspace() bool {
	var pkg struct {
		Workspaces any `json:"workspaces"`
	}
	_ = json.Unmarshal([]byte(f.read("package.json")), &pkg)
	return pkg.Workspaces != nil || f.has("pnpm-workspace.yaml")
}

// pnpmSuite is the suite of a workspace whose packages stormo can run itself, or
// why there is none.
func (f folder) pnpmSuite() (proposal, string) {
	no := func(why string, args ...any) (proposal, string) {
		return proposal{}, "pnpm-workspace.yaml: no job for the whole workspace, " + fmt.Sprintf(why, args...) +
			"; add a test script to package.json that runs the tests of the packages"
	}
	var ws struct {
		Packages []string `yaml:"packages"`
	}
	if yaml.Unmarshal([]byte(f.read("pnpm-workspace.yaml")), &ws) != nil || len(ws.Packages) == 0 {
		return no("its packages cannot be read")
	}
	s := &config.Suite{Type: config.SuitePnpm}
	for _, pattern := range ws.Packages {
		pattern = strings.TrimPrefix(pattern, "./")
		if strings.HasPrefix(pattern, "!") {
			return no("a suite cannot leave out packages as ! does")
		}
		s.Filter = append(s.Filter, "./"+pattern)
	}
	// What the runner and stormo validate will look at.
	dir := f.root.Name()
	packages, err := report.Packages(dir, s)
	if err != nil || len(packages) == 0 {
		return no("no package with a test script is found")
	}
	p := proposal{kind: "node", filter: s.Filter, tools: []string{"node", "pnpm"}, setup: "pnpm install", cache: []string{"node_modules"}}
	if f.has("pnpm-lock.yaml") {
		p.setup += " --frozen-lockfile"
	}
	for _, found := range packages {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		sub := folder{f.root, found.Dir}
		if json.Unmarshal([]byte(sub.read("package.json")), &pkg) != nil || !vitestScript.MatchString(pkg.Scripts["test"]) {
			return no("Stormo runs packages only when every test script is vitest, and that of %q is not", found.Dir)
		}
		p.cache = append(p.cache, path.Join(found.Dir, "node_modules"))
	}
	owners, err := config.TestPackages(dir)
	if err != nil {
		return no("its test files cannot be listed")
	}
	for _, owner := range owners {
		if !slices.ContainsFunc(packages, func(found report.Package) bool { return found.Dir == owner }) {
			return no("%q has test files and no test script in the workspace", owner)
		}
	}
	return p, ""
}

// The requirements files that the setup installs.
var requirementFiles = []string{"requirements.txt", "requirements-dev.txt", "requirements-test.txt",
	"requirements/requirements.txt", "requirements/base.txt", "requirements/dev.txt", "requirements/test.txt"}

// python returns the job of a python project, or why it gets none.
func (f folder) python() (proposal, bool, string) {
	var installed, requirements string
	for _, file := range requirementFiles {
		if f.has(file) {
			installed += " -r " + file
			requirements += f.read(file)
		}
	}
	if installed == "" && !f.has("pyproject.toml", "setup.py", "setup.cfg", "uv.lock", "poetry.lock") {
		if f.has("Pipfile") {
			return proposal{}, false, path.Join(f.dir, "Pipfile") + ": no job is proposed for a Pipfile alone: write its setup and command by hand"
		}
		return proposal{}, false, ""
	}
	p := proposal{kind: "python", tools: []string{"python"}, cache: []string{".venv"}}
	named := strings.Contains(requirements+f.read("pyproject.toml")+f.read("setup.cfg")+f.read("tox.ini")+f.read("Pipfile"), "pytest")
	pytest := named || f.has("pytest.ini", "conftest.py", "tests/conftest.py")
	python := ".venv/bin/python -m "
	switch {
	case f.has("uv.lock"):
		p.setup, python = "uv sync --frozen", "uv run "
		p.note = []string{"The nodes need uv."}
	case f.has("poetry.lock"):
		p.setup, python, p.env = "poetry install", "poetry run ", "POETRY_VIRTUALENVS_IN_PROJECT: \"true\""
		p.note = []string{"The nodes need poetry."}
	default:
		p.setup = "python3 -m venv .venv"
		install := installed
		if install == "" && f.has("pyproject.toml", "setup.py") {
			install = " -e ."
		}
		switch {
		case !pytest || strings.Contains(requirements, "pytest"):
		case named:
			install += " pytest" // named where pip does not look, such as an extra
		default:
			p.note = []string{"pytest is not among the dependencies: add it to requirements.txt, or \".venv/bin/pip install pytest\" to the setup."}
		}
		if install != "" {
			p.setup += " && .venv/bin/pip install" + install
		}
	}
	if pytest {
		// Only this format has the file of each test.
		p.run, p.report = python+"pytest -o junit_family=xunit1 --junitxml="+junitReport, junitReport
		p.rerun = p.run + " {{files}}"
		return p, true, ""
	}
	if !strings.HasSuffix(python, "-m ") {
		python += "python -m "
	}
	p.run = python + "unittest discover"
	p.note = append(p.note, "For report checks: add pytest to the project, then stormo init again.")
	if !slices.ContainsFunc([]string{"test*.py", "*/test*.py", "*/*/test*.py"}, func(pattern string) bool {
		found, _ := fs.Glob(f.root.FS(), path.Join(f.dir, pattern))
		return len(found) > 0
	}) {
		p.atLeast = map[string]string{"python": ">=3.12"}
		p.note = append(p.note, "No test file found: from Python 3.12 a run with no test fails, before it passes.")
	}
	return p, true, ""
}

var phpRunner = regexp.MustCompile(`^(vendor/bin/)?(phpunit|pest)$`)

func (f folder) php() (proposal, bool) {
	var c struct {
		Scripts    map[string]any `json:"scripts"`
		Require    map[string]any `json:"require"`
		RequireDev map[string]any `json:"require-dev"`
	}
	_ = json.Unmarshal([]byte(f.read("composer.json")), &c) // unreadable: nothing is found in it
	p := proposal{kind: "php", setup: "composer install --no-interaction", tools: []string{"php"}, cache: []string{"vendor"}}
	junit := " --log-junit " + junitReport
	if script := c.Scripts["test"]; script != nil {
		p.run = "composer test"
		if s, _ := script.(string); phpRunner.MatchString(s) {
			p.run, p.report = p.run+" --"+junit, junitReport
		} else {
			p.note = []string{"For report checks: make the test script write JUnit XML (--log-junit)."}
		}
		return p, true
	}
	binary := ""
	switch {
	case c.RequireDev["pestphp/pest"] != nil:
		binary = "vendor/bin/pest"
	case c.RequireDev["phpunit/phpunit"] != nil || f.has("phpunit.xml", "phpunit.xml.dist"):
		binary = "vendor/bin/phpunit"
	default:
		return p, false
	}
	p.run, p.report = binary+junit, junitReport
	return p, true
}

func (f folder) ruby() proposal {
	gems := f.read("Gemfile") + f.read("Gemfile.lock")
	p := proposal{kind: "ruby", setup: "bundle install", run: "bundle exec rake test", tools: []string{"ruby"},
		env: "BUNDLE_PATH: vendor/bundle", cache: []string{"vendor/bundle"}}
	switch {
	case f.has("spec") && strings.Contains(gems, "rspec"):
		p.run = "bundle exec rspec"
		if strings.Contains(gems, "rspec_junit_formatter") {
			p.run += " --format progress --format RspecJunitFormatter --out " + junitReport
			p.report, p.rerun = junitReport, p.run+" {{files}}"
		} else {
			p.note = []string{"For report checks: add rspec_junit_formatter to the Gemfile, then stormo init again."}
		}
		return p
	case f.has("bin/rails"):
		p.run = "bundle exec rails test"
	}
	p.note = []string{"For report checks: add a JUnit reporter to the Gemfile (minitest: minitest-reporters)."}
	return p
}

var (
	folderName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._ -]*$`)
	notInName  = regexp.MustCompile(`[^a-z0-9._-]+`)
	// Never a project of their own.
	skippedFolders = []string{"node_modules", "vendor", "target", "build", "dist", "bin", "obj", "testdata", "example", "examples", "third_party"}
	platformDirs   = []string{"android", "ios", "macos", "linux", "windows", "web"} // of a flutter app
)

// jobName makes a valid name out of any text.
func jobName(s string) string {
	s = strings.Trim(notInName.ReplaceAllString(strings.ToLower(s), "-"), "-._")
	if len(s) > 40 { // "test-" and a suffix are added, and a name has 63 at most
		s = s[:40]
	}
	if !config.ValidName(s) {
		return "project"
	}
	return s
}

// installsItself tells a folder with its own dependencies: the job of the same
// language at the root does not run its tests.
func (f folder) installsItself(kind string) bool {
	switch kind {
	case "node":
		_, locked := f.manager("")
		return locked
	case "python":
		return f.has(append([]string{"uv.lock", "poetry.lock"}, requirementFiles...)...)
	}
	return false
}

// propose writes the stormo.yaml for what the folder holds.
func propose(root *os.Root, name string) (string, error) {
	top := folder{root, "."}
	found, notes := top.detect(top)
	has := func(kind string) bool {
		return slices.ContainsFunc(found, func(p proposal) bool { return p.dir == "." && p.kind == kind })
	}
	for _, e := range top.files() {
		dir := e.Name()
		if !e.IsDir() || !folderName.MatchString(dir) || slices.Contains(skippedFolders, dir) ||
			has("flutter") && slices.Contains(platformDirs, dir) {
			continue
		}
		below, why := folder{root, dir}.detect(top)
		notes = append(notes, why...)
		for _, p := range below {
			switch {
			case has("make"):
				notes = append(notes, dir+" has no job of its own: make test at the root is taken to cover it")
			// A go.mod below is another module, which ./... does not reach.
			case p.kind == "go" || !has(p.kind) || (folder{root, dir}).installsItself(p.kind):
				found = append(found, p)
			default:
				notes = append(notes, dir+" has no job of its own: the "+p.kind+" job at the root is taken to cover it")
			}
		}
	}
	deeper, _ := fs.Glob(root.FS(), "*/*/go.mod")
	for _, file := range deeper {
		parts := strings.Split(file, "/")
		if folderName.MatchString(parts[0]) && folderName.MatchString(parts[1]) &&
			!slices.Contains(skippedFolders, parts[0]) && !slices.Contains(skippedFolders, parts[1]) {
			notes = append(notes, file+" is a module with no job: add one with cwd "+strconv.Quote(path.Dir(file)))
		}
	}
	if len(found) == 0 {
		return "", errors.New(strings.Join(append(notes, "no project with tests recognised here: write stormo.yaml by hand, "+
			"with version: 1, project, and jobs: {test: {run: <command>}}"), "; "))
	}

	var b strings.Builder
	b.WriteString("# Proposed by stormo init. Check the commands, then: stormo validate\n")
	for _, note := range slices.Compact(notes) {
		fmt.Fprintf(&b, "# %s\n", note)
	}
	fmt.Fprintf(&b, "version: 1\nproject: %s\njobs:\n", strconv.Quote(jobName(name)))
	taken := map[string]bool{}
	for _, p := range found {
		job := "test"
		if len(found) > 1 {
			of := p.dir
			if of == "." {
				of = p.kind
			}
			job = "test-" + jobName(of)
			if taken[job] {
				job += "-" + p.kind
			}
			for i := 2; taken[job]; i++ {
				job = fmt.Sprintf("test-%s-%d", p.kind, i)
			}
		}
		taken[job] = true
		p.write(&b, job)
	}
	return b.String(), nil
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

func (p proposal) write(b *strings.Builder, job string) {
	fmt.Fprintf(b, "  %s:\n", job)
	for _, note := range p.note {
		fmt.Fprintf(b, "    # %s\n", note)
	}
	setup := p.setup
	if p.dir != "." {
		fmt.Fprintf(b, "    cwd: %s\n", strconv.Quote(p.dir))
		// A setup runs at the root. One that installs a workspace stays there.
		if setup != "" && !slices.Contains(p.cache, "/node_modules") {
			dir := p.dir
			if !plainWord.MatchString(dir) {
				dir = "'" + dir + "'" // folderName has no quote
			}
			setup = "cd " + dir + " && " + setup
		}
	}
	if setup != "" {
		fmt.Fprintf(b, "    setup: %s\n", strconv.Quote(setup))
	}
	if len(p.tools) > 0 {
		slices.Sort(p.tools)
		var needs []string
		for _, tool := range slices.Compact(p.tools) {
			needs = append(needs, tool+": "+strconv.Quote(cmp.Or(p.atLeast[tool], "*")))
		}
		fmt.Fprintf(b, "    needs: { tools: { %s } }\n", strings.Join(needs, ", "))
	}
	if p.env != "" {
		fmt.Fprintf(b, "    env: { %s }\n", p.env)
	}
	if len(p.cache) > 0 {
		dirs := make([]string, len(p.cache))
		for i, c := range p.cache {
			if rest, ok := strings.CutPrefix(c, "/"); ok {
				dirs[i] = strconv.Quote(rest)
			} else {
				dirs[i] = strconv.Quote(path.Join(p.dir, c))
			}
		}
		fmt.Fprintf(b, "    cache_dirs: [%s]\n", strings.Join(dirs, ", "))
	}
	if p.filter != nil {
		filter := make([]string, len(p.filter))
		for i, f := range p.filter {
			filter[i] = strconv.Quote(f)
		}
		fmt.Fprintf(b, "    suite:\n      type: %s\n      filter: [%s]\n", config.SuitePnpm, strings.Join(filter, ", "))
		return
	}
	if p.report == "" {
		fmt.Fprintf(b, "    run: %s\n", strconv.Quote(p.run))
		return
	}
	fmt.Fprintf(b, "    suite:\n      type: junit\n      run: %s\n", strconv.Quote(p.run))
	if p.rerun != "" {
		fmt.Fprintf(b, "      rerun: %s\n", strconv.Quote(p.rerun))
	}
	fmt.Fprintf(b, "      reports: [%s]\n", strconv.Quote(path.Join(p.dir, p.report)))
}
