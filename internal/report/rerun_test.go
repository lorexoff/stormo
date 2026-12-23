package report

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// Names that a shell, an option parser or a pattern would take for something else.
var hostile = []string{
	`it's`, `say "hi"`, "$(touch pwned)", "`touch pwned`", "$HOME ${PATH}", "; touch pwned #", "a && b | c > pwned", `back\slash\`,
	"*", "?[a-z]*", "{a,b}", "~", " two  spaces ", "!!", `\d+.*(x)?|^$[a]{2}`, "()", "é ü 漢", "%s %d", "&", "'\"'\"'",
}

func failures(names ...string) (all []model.Failure) {
	for _, n := range names {
		all = append(all, model.Failure{Test: n, File: "test/" + n, Key: model.TestKey(n)})
	}
	return all
}

func shell(t *testing.T, dir, script string, env []string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return string(out)
}

// Names go from a report into a command: each stays one word, as it is.
func TestNamesAreNeverPartOfTheCommand(t *testing.T) {
	dir := t.TempDir()
	write := func(placeholder string) []string {
		script, env, err := Rerun(&config.Suite{Type: config.SuiteJUnit, Rerun: `printf '%s\n' ` + placeholder}, "", failures(hostile...))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(shell(t, dir, script, env), "\n"), "\n")
	}
	if got := write("{{names}}"); !slices.Equal(got, hostile) {
		t.Errorf("names: %q", got)
	}
	// A file is a word that means itself between double quotes too, where a script
	// of the project can put it.
	for _, name := range hostile {
		script, env, err := Rerun(&config.Suite{Type: config.SuiteJUnit, Rerun: `printf %s {{files}}`}, "", failures(name))
		if strings.ContainsAny(name, "\"$`\\!") {
			if err == nil || !strings.Contains(err.Error(), "run the whole job") {
				t.Errorf("file %q: %v", name, err)
			}
		} else if err != nil || shell(t, dir, script, env) != "test/"+name {
			t.Errorf("file %q: %v", name, err)
		}
	}
	pattern := write("{{regex}}")
	if len(pattern) != 1 || !strings.HasPrefix(pattern[0], "^(") || !strings.HasSuffix(pattern[0], ")$") {
		t.Fatalf("regex: %q", pattern)
	}
	re := regexp.MustCompile(pattern[0])
	for _, n := range hostile {
		if !re.MatchString(n) || re.MatchString(n+"x") || re.MatchString("x"+n) {
			t.Errorf("the pattern does not match %q alone", n)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("a name was run: %v", entries)
	}
	// Even where validation is wrong about what is quoted, nothing is run.
	script, env, _ := Rerun(&config.Suite{Type: config.SuiteJUnit, Rerun: `echo "{{names}}"; echo '{{names}}'`}, "", failures(hostile...))
	shell(t, dir, script, env)
	if m, _ := filepath.Glob(filepath.Join(dir, "pwned")); len(m) != 0 {
		t.Error("a name was run")
	}
}

func TestWhatCannotBeAskedForAgain(t *testing.T) {
	whole := model.Failure{Test: "t", File: "a.ts", Key: "k"}
	change := func(f func(*model.Failure)) model.Failure { g := whole; f(&g); return g }
	for name, c := range map[string]struct {
		rerun string
		f     model.Failure
		want  string
	}{
		"no command":          {"", whole, "rerun: \"npx jest -- {{files}}\""},
		"cut name":            {"x {{names}}", change(func(f *model.Failure) { f.Cut = "test" }), "cut"},
		"cut name in regex":   {"x {{regex}}", change(func(f *model.Failure) { f.Cut = "package,test" }), "cut"},
		"cut file":            {"x {{files}}", change(func(f *model.Failure) { f.Cut = "file" }), "not known for sure"},
		"file for a shell":    {"x {{files}}", change(func(f *model.Failure) { f.File = "routes/$id.test.ts" }), "run the whole job"},
		"no file":             {"x {{files}}", change(func(f *model.Failure) { f.File = "" }), "{{regex}}"},
		"option":              {"x {{names}}", change(func(f *model.Failure) { f.Test = "-exec=rm" }), "option"},
		"failure of a suite":  {"x {{names}}", change(func(f *model.Failure) { f.Suite = true }), "not of a test"},
		"of an older version": {"x {{names}}", change(func(f *model.Failure) { f.Key = "" }), "older"},
	} {
		_, _, err := Rerun(&config.Suite{Type: config.SuiteJUnit, Run: "npx jest --", Rerun: c.rerun}, "", []model.Failure{c.f})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The name of a file does not matter to a command that does not get it.
	if _, _, err := Rerun(&config.Suite{Rerun: "x {{names}}"}, "", []model.Failure{change(func(f *model.Failure) { f.File = "routes/$id.test.ts" })}); err != nil {
		t.Error(err)
	}
	// What a command does not use does not stop it, and a file is never an option.
	f := change(func(f *model.Failure) { f.Test, f.Cut, f.File = "-x", "test", "-rf" })
	script, env, err := Rerun(&config.Suite{Type: config.SuiteJUnit, Rerun: "echo {{files}}"}, "", []model.Failure{f, f})
	if err != nil {
		t.Fatal(err)
	}
	if got := shell(t, t.TempDir(), script, env); got != "./-rf\n" {
		t.Errorf("%q", got)
	}
}

// A failure says when it cannot be told from another executed test.
func TestSharedNames(t *testing.T) {
	root := t.TempDir()
	write(t, root, "r.xml", `<testsuite><testcase name="adds"><failure message="m"/></testcase><testcase name="adds"/><testcase name="one"><failure message="m"/></testcase>`+
		`<testcase name="off"><skipped/></testcase><testcase name="off"><failure message="m"/></testcase></testsuite>`)
	write(t, root, "p/package.json", `{"name":"p","scripts":{"test":"x"}}`)
	for kind, v := range map[string]Verdict{
		"junit": VerifyJUnit(root, "", &config.Suite{Reports: []string{"r.xml"}}, []string{"r.xml"}, nil),
		"pnpm":  Verify(root, &config.Suite{Filter: []string{"p"}}, map[string]string{"p": filepath.Join(root, "r.xml")}, nil),
	} {
		var got []bool
		for _, f := range v.Failures {
			got = append(got, f.Shared)
		}
		if !slices.Equal(got, []bool{true, false, false}) {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

// Texts are cut, identities are not: two long names stay two tests.
func TestIdentityIsOfTheWholeName(t *testing.T) {
	long := strings.Repeat("n", 400)
	verdict := func(root, secret string) Verdict {
		write(t, root, "a.py", "")
		write(t, root, "r.xml", `<testsuite><testcase classname="c" file="`+root+`/a.py" name="`+long+`1"><failure message="m"/></testcase>`+
			`<testcase classname="c" file="a.py" name="`+long+`2"><failure message="m"/></testcase>`+
			`<testcase classname="c" name="key `+secret+`"><failure message="m"/></testcase>`+
			`<testcase classname="c" name="two&#10;lines"><failure message="m"/></testcase>`+
			`<testcase classname="c" name="plain" file="`+root+`/a.py"><failure message="m"/></testcase>`+
			`<testcase classname="c" name="skipped"><skipped/></testcase><failure message="teardown"/></testsuite>`)
		return VerifyJUnit(root, "", &config.Suite{Reports: []string{"r.xml"}}, []string{"r.xml"}, []string{secret})
	}
	a, b := verdict(t.TempDir(), "s3cretvalue"), verdict(t.TempDir(), "an0thervalue")
	seen := map[string]bool{}
	for i, f := range a.Failures {
		if f.Key == "" || seen[f.Key] {
			t.Errorf("%d: key %q", i, f.Key)
		}
		seen[f.Key] = true
		// Neither the node nor the value of a secret is part of it.
		if g := b.Failures[i]; f != g {
			t.Errorf("%+v is not %+v", f, g)
		}
		if !f.Suite && a.Ran[f.Key] != 1 {
			t.Errorf("%q did not run", f.Test)
		}
	}
	if len(a.Ran) != 5 {
		t.Errorf("%d tests ran", len(a.Ran))
	}
	var cut []string
	for _, f := range a.Failures {
		if !f.Suite {
			cut = append(cut, f.Cut)
		}
	}
	if !slices.Equal(cut, []string{"test", "test", "test", "test", ""}) {
		t.Errorf("cut: %q", cut)
	}
}
