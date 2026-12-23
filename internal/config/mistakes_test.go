package config

import (
	"strings"
	"testing"
)

func junit(rerun string) string {
	return "jobs:\n  t:\n    suite:\n      type: junit\n      run: x\n      reports: [r.xml]\n      rerun: |\n        " +
		strings.ReplaceAll(rerun, "\n    ", "\n        ") + "\n"
}

// Each of these mistakes is refused, with words that say where it is.
func TestMistakesAreRefused(t *testing.T) {
	for text, want := range map[string][]string{
		"jobs:\n  t: { run: x, timeout: -5m }\n":                                                      {"job t", "timeout"},
		"jobs:\n  t: { run: x, cwd: ../../x }\n":                                                      {"job t", "cwd"},
		"jobs:\n  t: { run: x, cwd: /tmp }\n":                                                         {"job t", "cwd"},
		"jobs:\n  t: { run: x, artifacts: [\"../x\"] }\n":                                             {"job t", "artifacts", "../x"},
		"jobs:\n  t: { run: x, artifacts: [/etc/passwd] }\n":                                          {"job t", "artifacts", "/etc/passwd"},
		"jobs:\n  t: { run: x, artifacts: [\"\"] }\n":                                                 {"job t", "artifacts"},
		"setup: { secrets: [T] }\njobs:\n  t: { run: x }\n":                                           {"setup", "run"},
		"setup: { inputs: [a] }\njobs:\n  t: { run: x }\n":                                            {"setup", "run"},
		"jobs:\n  t:\n    run: x\n    setup: { secrets: [T] }\n":                                      {"job t", "setup", "run"},
		"setup:\n  run: a\n  run: b\njobs:\n  t: { run: x }\n":                                        {"line 4", `"run" already defined at line 3`},
		"jobs:\n  t: { run: x }\n---\njobs: {}\n":                                                     {"line 4", "second document"},
		"jobs:\n  t: { run: x }\n---\n[\n":                                                            {"line"},
		junit("go test ./..."):                                                                        {"job t", "suite.rerun", "{{regex}}"},
		junit("go test -run '{{regex}}'"):                                                             {"job t", "suite.rerun", "quotes"},
		junit(`sh -c "go test -run {{regex}}"`):                                                       {"job t", "suite.rerun", "quotes"},
		junit("x=`go test -run {{regex}}`"):                                                           {"job t", "suite.rerun", "quotes"},
		junit(`echo "a\"" 'b' "it's {{names}}"`):                                                      {"job t", "suite.rerun", "quotes"},
		junit("sh <<X\n    go test {{names}}\n    X"):                                                 {"job t", "suite.rerun", "<<"},
		"jobs:\n  t: { suite: { type: pnpm-packages, filter: [\"./*\"], rerun: \"x {{files}}\" } }\n": {"job t", "rerun", "junit"},
	} {
		p, s, err := loadText(t, "project: p\n"+text)
		if err == nil {
			for _, e := range Validate(p, s, t.TempDir()) {
				err = e
			}
		}
		for _, word := range want {
			if err == nil || !strings.Contains(err.Error(), word) {
				t.Errorf("%q: %v, want %q", text, err, word)
			}
		}
	}
	for _, text := range []string{
		"---\njobs:\n  t: { run: x, cwd: ./web, artifacts: [./dist/**], timeout: 5m }\n",
		"jobs:\n  t: { run: x }\n---\n# nothing more\n",
		junit(`FOO="a b" run 'x' \' {{files}} --only {{names}} -t={{regex}}`),
	} {
		p, s, err := loadText(t, "project: p\n"+text)
		if strings.HasPrefix(text, "---") {
			p, s, err = loadText(t, "---\nproject: p\n"+text[4:])
		}
		if err != nil {
			t.Fatal(text, err)
		}
		if errs := Validate(p, s, t.TempDir()); len(errs) > 0 {
			t.Error(text, errs)
		}
	}
}
