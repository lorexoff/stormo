package report

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// The file of a test is one that is there, whoever wrote the report, and its
// path is from the root for who reads the result.
func TestFileOfAJUnitTest(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	for _, f := range []string{"web/src/a.test.ts", "web/both.py", "both.py", "tests/b.py", "lib/c.rb", "web/dir/x"} {
		write(t, root, f, "")
	}
	write(t, outside, "o.py", "")
	if err := os.Symlink(outside, filepath.Join(root, "web", "out")); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		attrs, text, file string
		line              int
		sure              bool
	}{
		// Relative to where the command ran, else to the root.
		{`file="src/a.test.ts"`, "", "web/src/a.test.ts", 0, true},
		{`file="./src/a.test.ts" line="4"`, "", "web/src/a.test.ts", 4, true},
		{`file="both.py"`, "", "web/both.py", 0, true},
		{`file="tests/b.py"`, "", "tests/b.py", 0, true},
		{`file="../lib/c.rb"`, "", "lib/c.rb", 0, true},
		{`file="` + root + `/both.py"`, "", "both.py", 0, true},
		{`file="` + real + `/web/both.py"`, "", "web/both.py", 0, true},
		// Without a file, a classname that is one.
		{`classname="src/a.test.ts"`, "", "web/src/a.test.ts", 0, true},
		{`classname="example.C"`, "", "", 0, false},
		{`classname="dir"`, "", "", 0, false},
		// Not there, or not in the project: as the report says, and not for sure.
		{`file="src/gone.ts" line="4"`, "", "src/gone.ts", 4, false},
		{`file="out/o.py"`, "", "out/o.py", 0, false},
		{`file="../../o.py"`, "", "../../o.py", 0, false},
		{`classname="out/o.py"`, "", "", 0, false},
		// Only a place in a stack: maybe that of a helper.
		{`classname="C"`, " ❯ src/a.test.ts:7:1", "web/src/a.test.ts", 7, false},
		// The place in the text is better than the attribute.
		{`file="tests/b.py" line="3"`, "x\ntests/b.py:12: AssertionError\ntests/b.py:40: in f", "tests/b.py", 12, true},
		{`file="src/a.test.ts" line="3"`, "at mysrc/a.test.ts:8 (" + root + "/web/src/a.test.ts:9:5)", "web/src/a.test.ts", 9, true},
		{`file="src/a.test.ts" line="3"`, "# ./src/a.test.ts:6:in x", "web/src/a.test.ts", 6, true},
		{`file="src/a.test.ts" line="3"`, "other/src/a.test.ts:8 src/a.test.tsx:9", "web/src/a.test.ts", 3, true},
		{`classname="src/a.test.ts"`, " ❯ src/x.ts:2:1\n ❯ src/a.test.ts:7:1", "web/src/a.test.ts", 7, true},
	} {
		write(t, root, "r.xml", `<testsuite name="s"><testcase name="n" `+c.attrs+`><failure message="m">`+c.text+`</failure></testcase></testsuite>`)
		v := VerifyJUnit(root, "web", &config.Suite{Reports: []string{"r.xml"}}, []string{"r.xml"}, nil)
		if len(v.Failures) != 1 {
			t.Fatalf("%s: %+v", c.attrs, v)
		}
		f := v.Failures[0]
		if f.File != c.file || f.Line != c.line || (f.Cut == "") != (c.sure || c.file == "") {
			t.Errorf("%s %q: %s:%d, cut %q", c.attrs, c.text, f.File, f.Line, f.Cut)
		}
		_, _, err := Rerun(&config.Suite{Rerun: "x {{files}}"}, "web", v.Failures)
		if (err == nil) != c.sure {
			t.Errorf("%s: asked for again: %v", c.attrs, err)
		}
	}

	// The name of the suite counts too.
	write(t, root, "r.xml", `<testsuites name="x"><testsuite name="src/a.test.ts"><testcase name="n" classname="C"><failure message="m"/></testcase></testsuite></testsuites>`)
	v := VerifyJUnit(root, "web", &config.Suite{Reports: []string{"r.xml"}}, []string{"r.xml"}, nil)
	if f := v.Failures[0]; f.File != "web/src/a.test.ts" || f.Cut != "" {
		t.Errorf("%+v", f)
	}
}

// A test is the same one also after its file is gone, or the file of another.
func TestIdentityDoesNotNeedTheFile(t *testing.T) {
	root := t.TempDir()
	key := func(attrs string) string {
		write(t, root, "r.xml", `<testsuite><testcase name="n" `+attrs+`><failure message="m"/></testcase></testsuite>`)
		return VerifyJUnit(root, "web", &config.Suite{Reports: []string{"r.xml"}}, []string{"r.xml"}, nil).Failures[0].Key
	}
	for _, attrs := range []string{`classname="a.test.ts"`, `classname="C" file="a.test.ts"`} {
		before := key(attrs)
		write(t, root, "web/a.test.ts", "")
		if there := key(attrs); there != before {
			t.Errorf("%s: another test with the file", attrs)
		}
		if err := os.Remove(filepath.Join(root, "web", "a.test.ts")); err != nil {
			t.Fatal(err)
		}
	}
}

// Files are given to the command as seen from where it runs.
func TestFilesAreFromTheFolderOfTheCommand(t *testing.T) {
	var only []model.Failure
	for _, f := range []string{"web/src/a.ts", "lib/b.ts", "web/-c.ts"} {
		only = append(only, model.Failure{Test: "t", File: f, Key: model.TestKey(f)})
	}
	for cwd, want := range map[string]string{
		"":      "web/src/a.ts lib/b.ts web/-c.ts\n",
		"web":   "src/a.ts ../lib/b.ts ./-c.ts\n",
		"./web": "src/a.ts ../lib/b.ts ./-c.ts\n",
	} {
		script, env, err := Rerun(&config.Suite{Rerun: "echo {{files}}"}, cwd, only)
		if err != nil {
			t.Fatal(err)
		}
		if got := shell(t, t.TempDir(), script, env); got != want {
			t.Errorf("%q: %q", cwd, got)
		}
	}
}
