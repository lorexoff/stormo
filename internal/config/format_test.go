package config

import (
	"slices"
	"strings"
	"testing"
)

// check loads and validates text, and returns every problem as one string.
func check(t *testing.T, text string) string {
	t.Helper()
	p, s, err := loadText(t, text)
	if err != nil {
		return err.Error()
	}
	var out []string
	for _, e := range Validate(p, s, t.TempDir()) {
		out = append(out, e.Error())
	}
	return strings.Join(out, "\n")
}

func TestVersion(t *testing.T) {
	const jobs = "project: p\njobs:\n  t: { run: x }\n"
	for _, text := range []string{jobs, "version: 1\n" + jobs} {
		if got := check(t, text); got != "" {
			t.Errorf("%q: %s", text, got)
		}
	}
	for _, v := range []string{"0", "2"} {
		if got := check(t, "version: "+v+"\n"+jobs); !strings.Contains(got, "version: 1") {
			t.Errorf("version %s: %q", v, got)
		}
	}
}

func TestSetupAcceptsCommandOrSecrets(t *testing.T) {
	p, s, err := loadText(t, `project: p
setup: { run: npm ci, secrets: [NPM_TOKEN] }
jobs:
  a:
    setup: make deps
    run: x
    secrets: [API_KEY, _X9]
  b:
    setup: { run: y, secrets: [OTHER] }
    run: x
`)
	if err != nil {
		t.Fatal(err)
	}
	a, b := p.Jobs["a"], p.Jobs["b"]
	if p.Setup != "npm ci" || !slices.Equal(p.SetupSecrets, []string{"NPM_TOKEN"}) ||
		a.Setup != "make deps" || a.SetupSecrets != nil || !slices.Equal(a.Secrets, []string{"API_KEY", "_X9"}) ||
		b.Setup != "y" || !slices.Equal(b.SetupSecrets, []string{"OTHER"}) {
		t.Fatalf("%+v %+v %+v", p, a, b)
	}
	if errs := Validate(p, s, t.TempDir()); len(errs) > 0 {
		t.Fatal(errs)
	}
}

func TestSecretNames(t *testing.T) {
	for _, text := range []string{
		"project: p\njobs:\n  t: { run: x, secrets: [npm_token] }\n",
		"project: p\njobs:\n  t: { run: x, secrets: [9X] }\n",
		"project: p\njobs:\n  t:\n    run: x\n    setup: { run: y, secrets: [A-B] }\n",
		"project: p\nsetup: { run: y, secrets: [''] }\njobs:\n  t: { run: x }\n",
	} {
		if got := check(t, text); !strings.Contains(got, "secret") || !strings.Contains(got, "[A-Z_][A-Z0-9_]*") {
			t.Errorf("%q: %q", text, got)
		}
	}
	// A value written where a name goes is not repeated to whoever reads.
	got := check(t, "project: p\njobs:\n  t: { run: x, secrets: ['TOKEN=hunter2'] }\n")
	if !strings.Contains(got, "TOKEN") || strings.Contains(got, "hunter2") {
		t.Errorf("%q", got)
	}
}

func TestToolVersions(t *testing.T) {
	for want, ok := range map[string]bool{
		"*": true, "24": true, "v10.30.3": true, ">=24": true, ">= 1.24.1": true, "1.24rc1": true, "1.0.0-beta.2": true,
		"": false, "^24": false, "~1.2": false, ">24": false, "<=3": false, "24.x": false, ">=latest": false, ">=20 <25": false,
	} {
		got := check(t, "project: p\njobs:\n  t:\n    run: x\n    needs: { tools: { node: \""+want+"\" } }\n")
		if ok != (got == "") || !ok && !strings.Contains(got, ">=") {
			t.Errorf("%q: %q", want, got)
		}
	}
}

// An unknown key says its line and the key it was meant to be.
func TestUnknownKeySuggestsTheNearest(t *testing.T) {
	for text, want := range map[string][]string{
		"project: p\njobs:\n  t:\n    run: x\n    retyr: never\n":                     {"line 5", "retyr", `"retry"`},
		"project: p\nsetup: { rnu: x }\n":                                             {"line 2", "rnu", `"run"`},
		"project: p\njobs:\n  t:\n    setup: { run: x, secret: [A] }\n":               {"line 4", `"secrets"`},
		"project: p\njobs:\n  t:\n    suite: { type: junit, report: [a] }\n":          {"line 4", `"reports"`},
		"project: p\njobs:\n  t:\n    suite:\n      require_executed: [{ feild: a }]": {"line 5", `"field"`},
		"projet: p\n": {"line 1", `"project"`},
	} {
		got := check(t, text)
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%q: %q lacks %q", text, got, w)
			}
		}
	}
	if got := check(t, "project: p\nzzzzzzzz: 1\n"); !strings.Contains(got, "zzzzzzzz") || strings.Contains(got, "did you mean") {
		t.Errorf("%q", got)
	}
}

func TestSuiteFields(t *testing.T) {
	suite := func(s string) string {
		return check(t, "project: p\njobs:\n  t:\n    suite: "+s+"\n")
	}
	if got := suite(`{ type: junit, run: go test, reports: ["r/**/*.xml", ./r.xml], require_executed: [{ field: classname, match: "**/integration" }] }`); got != "" {
		t.Error(got)
	}
	for text, want := range map[string]string{
		`{ type: junit, reports: [r.xml] }`:                                                     "run",
		`{ type: junit, run: x }`:                                                               "reports",
		`{ type: junit, run: x, reports: [""] }`:                                                "reports",
		`{ type: junit, run: x, reports: [../r.xml] }`:                                          "reports",
		`{ type: junit, run: x, reports: [/tmp/r.xml] }`:                                        "reports",
		`{ type: junit, run: x, reports: [r], filter: [a] }`:                                    "filter",
		`{ type: junit, run: x, reports: [r], no_tests: [a] }`:                                  "no_tests",
		`{ type: junit, run: x, reports: [r], require_executed: [a] }`:                          "{ field: file, match:",
		`{ type: junit, run: x, reports: [r], require_executed: [{ field: class, match: a }] }`: "classname",
		`{ type: junit, run: x, reports: [r], require_executed: [{ field: name }] }`:            "match",
		`{ type: pnpm-packages, filter: [a], run: x }`:                                          "run",
		`{ type: pnpm-packages, filter: [a], reports: [x] }`:                                    "reports",
		`{ type: pnpm-packages, filter: [a], require_executed: [{ field: file, match: x }] }`:   `"x"`,
		`{ type: pnpm-packages, filter: [a], require_executed: [""] }`:                          "require_executed",
		`{ type: jest }`: "junit or pnpm-packages",
	} {
		if got := suite(text); !strings.Contains(got, want) {
			t.Errorf("%s: %q lacks %q", text, got, want)
		}
	}
}
