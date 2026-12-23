package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/report"
)

// A second project is never left out without a word.
func TestInitSecondProjectOfTheSameKind(t *testing.T) {
	const script = `{"scripts":{"test":"jest"}}`
	text, p := valid(t, tree(t, map[string]string{
		"package.json": script, "package-lock.json": "{}",
		"client/package.json": script, "client/package-lock.json": "{}",
		"lib/package.json": script,
	}))
	if len(p.Jobs) != 2 || p.Jobs["test-client"].Setup != "cd client && npm ci" || !strings.Contains(text, "# lib has no job of its own") {
		t.Fatal(text)
	}
	text, p = valid(t, tree(t, map[string]string{
		"requirements.txt": "pytest\n", "worker/requirements.txt": "pytest\n", "tools/pyproject.toml": "[project]\n",
	}))
	if len(p.Jobs) != 2 || p.Jobs["test-worker"].Cwd != "worker" || !strings.Contains(text, "# tools has no job of its own") {
		t.Fatal(text)
	}
	text, _ = valid(t, tree(t, map[string]string{"Cargo.toml": "[workspace]\n", "core/Cargo.toml": "[package]\n"}))
	if !strings.Contains(text, "# core has no job of its own") {
		t.Fatal(text)
	}
}

// A proposal installs what it runs, or says what is missing.
func TestInitPythonInstallsItsRunner(t *testing.T) {
	const pip = "python3 -m venv .venv && .venv/bin/pip install "
	for name, c := range map[string]struct {
		files   map[string]string
		setup   string
		comment string
	}{
		"extra": {map[string]string{"pyproject.toml": "[project.optional-dependencies]\ndev = ['pytest']\n"},
			pip + "-e . pytest", ""},
		"requirements folder": {map[string]string{"requirements/dev.txt": "pytest\n", "pytest.ini": "[pytest]\n"},
			pip + "-r requirements/dev.txt", ""},
		"tox": {map[string]string{"requirements.txt": "flask\n", "tox.ini": "[testenv]\ndeps = pytest\n"},
			pip + "-r requirements.txt pytest", ""},
		"not named": {map[string]string{"requirements.txt": "flask\n", "conftest.py": ""},
			pip + "-r requirements.txt", "# pytest is not among the dependencies"},
	} {
		text, p := valid(t, tree(t, c.files))
		if j := p.Jobs["test"]; j.Setup != c.setup || !strings.Contains(commandOf(j), "-m pytest") ||
			!strings.Contains(text, c.comment) || c.comment == "" && strings.Contains(text, "not among") {
			t.Errorf("%s:\n%s", name, text)
		}
	}
	dir := tree(t, map[string]string{"Pipfile": "[dev-packages]\npytest = \"*\"\n"})
	if code, out, errOut := stormoIn(dir, "", "init"); code != 4 || out != "" || !strings.Contains(errOut, "Pipfile") {
		t.Fatalf("exit %d %q %q", code, out, errOut)
	}
}

// Only a workspace is installed from the root.
func TestInitNodeSharesTheRootOnlyAsWorkspace(t *testing.T) {
	const script = `{"scripts":{"test":"jest"}}`
	_, p := valid(t, tree(t, map[string]string{"package.json": `{}`, "package-lock.json": "{}", "web/package.json": script}))
	if j := p.Jobs["test"]; j.Setup != "cd web && npm install" || slices.Contains(j.CacheDirs, "node_modules") {
		t.Errorf("tooling lock at the root: %q %v", j.Setup, j.CacheDirs)
	}
	_, p = valid(t, tree(t, map[string]string{"package.json": `{"workspaces":["web"]}`, "package-lock.json": "{}", "web/package.json": script}))
	if j := p.Jobs["test"]; j.Setup != "npm ci" || !slices.Contains(j.CacheDirs, "node_modules") {
		t.Errorf("workspace: %q %v", j.Setup, j.CacheDirs)
	}
}

// A test target of make does not take the checks on the reports away.
func TestInitMakeAndReports(t *testing.T) {
	text, p := valid(t, tree(t, map[string]string{
		"go.mod": "module example\n\ntool gotest.tools/gotestsum\n", "Makefile": "test:\n\tgo test ./...\n",
	}))
	if j := p.Jobs["test"]; len(p.Jobs) != 1 || j.Suite == nil || !strings.Contains(text, "`make test`") {
		t.Fatal(text)
	}
	text, p = valid(t, tree(t, map[string]string{"go.mod": "module example\n", "Makefile": "test:\n\techo ok\n"}))
	if p.Jobs["test"].Run != "make test" || !strings.Contains(text, "cannot tell whether tests ran") || !strings.Contains(text, "gotestsum") {
		t.Fatal(text)
	}
}

// A long folder name still gives a name that validate accepts.
func TestInitLongFolderName(t *testing.T) {
	long := strings.Repeat("a", 70)
	valid(t, tree(t, map[string]string{"go.mod": "module example\n", long + "/go.mod": "module sub\n"}))
}

// A nested module without a job is mentioned, and the Python version that init
// asks for depends on whether there are tests.
func TestInitGaps(t *testing.T) {
	text, _ := valid(t, tree(t, map[string]string{"go.mod": "module example\n", "services/api/go.mod": "module api\n"}))
	if !strings.Contains(text, "# services/api/go.mod is a module with no job") {
		t.Error(text)
	}
	// A python project without tests: before 3.12 unittest passes on none.
	_, p := valid(t, tree(t, map[string]string{"pyproject.toml": "[project]\n"}))
	if p.Jobs["test"].Needs.Tools["python"] != ">=3.12" {
		t.Error(p.Jobs["test"].Needs.Tools)
	}
	_, p = valid(t, tree(t, map[string]string{"pyproject.toml": "[project]\n", "tests/test_a.py": ""}))
	if p.Jobs["test"].Needs.Tools["python"] != "*" {
		t.Error(p.Jobs["test"].Needs.Tools)
	}
}

func TestInitPnpmWorkspace(t *testing.T) {
	files := func(change map[string]string) map[string]string {
		all := map[string]string{
			"package.json": `{"private":true}`, "pnpm-lock.yaml": "",
			"pnpm-workspace.yaml":       "packages:\n  - 'packages/*'\n  - web\n",
			"packages/a/package.json":   `{"name":"a","scripts":{"test":"vitest run"}}`,
			"packages/a/a.test.ts":      "",
			"packages/lib/package.json": `{"name":"lib"}`,
			"web/package.json":          `{"name":"web","scripts":{"test":"vitest"}}`,
		}
		for k, v := range change {
			all[k] = v
		}
		return all
	}
	dir := tree(t, files(nil))
	text, p := valid(t, dir)
	j := p.Jobs["test"]
	if len(p.Jobs) != 1 || j.Suite == nil || j.Suite.Type != config.SuitePnpm || j.Setup != "pnpm install --frozen-lockfile" ||
		!slices.Contains(j.CacheDirs, "packages/a/node_modules") {
		t.Fatal(text)
	}
	if found, err := report.Packages(dir, j.Suite); err != nil || len(found) != 2 {
		t.Fatalf("%v %v", found, err)
	}
	for name, change := range map[string]map[string]string{
		"another runner":         {"web/package.json": `{"scripts":{"test":"jest"}}`},
		"tests outside":          {"e2e/package.json": `{}`, "e2e/x.spec.ts": ""},
		"tests without a script": {"packages/lib/x.test.ts": ""},
		"exclusion":              {"pnpm-workspace.yaml": "packages:\n  - 'packages/*'\n  - '!packages/a'\n"},
	} {
		dir := tree(t, files(change))
		code, out, errOut := stormoIn(dir, "", "init")
		if strings.Contains(out, "pnpm-packages") || !strings.Contains(out+errOut, "pnpm-workspace.yaml") || code != 0 && code != 4 {
			t.Errorf("%s: exit %d\n%s%s", name, code, out, errOut)
		}
	}
}

// The runner of bun is needed whichever manager starts the script, and does not
// make the folder of its report.
func TestInitBunTest(t *testing.T) {
	_, p := valid(t, tree(t, map[string]string{"package.json": `{"scripts":{"test":"bun test"}}`}))
	j := p.Jobs["test"]
	if _, ok := j.Needs.Tools["bun"]; !ok || !strings.HasPrefix(j.Suite.Run, "mkdir -p reports && npm test ") {
		t.Errorf("%v %q", j.Needs.Tools, j.Suite.Run)
	}
}
