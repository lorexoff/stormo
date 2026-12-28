package model

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestOneLine(t *testing.T) {
	for in, want := range map[string]string{
		"a\nb\r\tc":                "a b  c",
		"x\u2028next:\u2029z":      "x next: z",
		"\x1b[31mred\u009b\x7f":    "[31mred",
		"abc\u202egnp.exe\u2066":   "abcgnp.exe",
		"0123456789":               "0123456789",
		"0123456789a":              "0123456...",
		"012345\u00e8789":          "012345...", // never half a character
		strings.Repeat("\n", 2000): "       ...",
	} {
		if got := OneLine(in, 10); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := OneLine("👩\u200d👧", 20); got != "👩\u200d👧" {
		t.Errorf("%q", got)
	}
}

// What a node says about the tests is bounded and clean, whatever it sends, and
// doing it twice changes nothing: node and coordinator both do it.
func TestOutcomeIsBounded(t *testing.T) {
	long := strings.Repeat("<\n", 1<<20)
	o := Outcome{Tests: &Tests{Executed: -1, Failed: 5000, Skipped: -3}, Tools: map[string]string{}}
	for range 5000 {
		o.Tests.Failures = append(o.Tests.Failures, Failure{Package: long, Test: long, File: long, Line: -7, Message: long, Key: long, Cut: "x", Status: long})
		o.Tests.Problems = append(o.Tests.Problems, long)
	}
	for i := range 500 {
		o.Tools[fmt.Sprintf("%03d\n", i)+long] = long
	}
	given := o.Tests
	o.Bound()
	if len(given.Failures) != 5000 || given.Executed != -1 {
		t.Error("the value of the caller has changed")
	}
	if n := len(o.Tests.Failures); n == 0 || n > MaxFailures || len(o.Tests.Problems) != MaxProblems || len(o.Tools) != maxTools {
		t.Errorf("%d failures, %d problems, %d tools", n, len(o.Tests.Problems), len(o.Tools))
	}
	if o.Tests.Executed != 0 || o.Tests.Skipped != 0 || o.Tests.Failed != 5000 || o.Tests.Failures[0].Line != 0 {
		t.Errorf("%d %d %d, line %d", o.Tests.Executed, o.Tests.Skipped, o.Tests.Failed, o.Tests.Failures[0].Line)
	}
	b, err := json.Marshal(o)
	if err != nil || len(b) > 480<<10 || strings.Contains(string(b), `\n`) {
		t.Errorf("%d bytes, %v", len(b), err)
	}
	once := o
	o.Bound()
	if !reflect.DeepEqual(o, once) {
		t.Error("bounded again, it is another one")
	}

	small := Outcome{Tests: &Tests{Failures: make([]Failure, 101), Problems: []string{"a"}}, Tools: map[string]string{"go": "1.26"}}
	small.Bound()
	if len(small.Tests.Failures) != 100 || small.Tools["go"] != "1.26" || small.Tests.Problems[0] != "a" {
		t.Errorf("%+v %v", small.Tests, small.Tools)
	}
	var none Outcome
	none.Bound()
	if none.Tests != nil || none.Tools != nil {
		t.Errorf("%+v", none)
	}
}

func TestFailureText(t *testing.T) {
	for want, f := range map[string]Failure{
		"a/b.ts:4  adds  got 3": {Package: "a", File: "a/b.ts", Line: 4, Test: "adds", Message: "got 3"},
		"a/b.ts  adds  got 3":   {File: "a/b.ts", Test: "adds", Message: "got 3"},
		"x/pkg  TestA  boom":    {Package: "x/pkg", Line: 4, Test: "TestA", Message: "boom"},
		"TestA":                 {Test: "TestA"},
	} {
		if got := f.String(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// The status reads the last results of every node: a text without a limit would make
// it slow for everybody.
func TestTextOfAnOutcomeIsBounded(t *testing.T) {
	long := strings.Repeat("line \u00e8\n", 200_000)
	o := Outcome{Reason: long, Summary: long, Stage: strings.Repeat("s", 300)}
	o.Bound()
	for what, s := range map[string]string{"reason": o.Reason, "summary": o.Summary} {
		if len(s) > 64<<10 || len(s) < 60<<10 || !utf8.ValidString(s) || !strings.HasPrefix(s, "line \u00e8\nline ") {
			t.Errorf("%s: %d bytes, %q...", what, len(s), s[:20])
		}
	}
	if len(o.Stage) > 40 {
		t.Errorf("stage: %d bytes", len(o.Stage))
	}
	again := o
	if again.Bound(); again.Reason != o.Reason || again.Summary != o.Summary || again.Stage != o.Stage {
		t.Error("doing it again changes it")
	}
	// The most that an agent sends: 32 KiB, and the names of what is missing.
	honest := strings.Repeat("x", 58<<10)
	o = Outcome{Summary: honest}
	if o.Bound(); o.Summary != honest {
		t.Error("an honest summary was cut")
	}
}

// The hashes of the tests are hashes, or nothing: they come from a node.
func TestBoundDropsAMalformedSet(t *testing.T) {
	good := TestKey("a")
	for set, want := range map[string]string{good: good, "abc": "", good + "0": "", "x\nnext: run": ""} {
		o := Outcome{Tests: &Tests{Set: set, All: set}}
		o.Bound()
		if o.Tests.Set != want || o.Tests.All != want {
			t.Errorf("%q: %q and %q, want %q", set, o.Tests.Set, o.Tests.All, want)
		}
	}
}

// Nothing that a person cannot see reaches who reads for them.
func TestOneLineDropsWhatIsNotSeen(t *testing.T) {
	// A zero width space, a tag, a selector of the second set; a joiner and the
	// selector that makes an emoji stay.
	in := "a\u200bb\u200dc\U000E0001\U000E0069\U000E007Fd\U000E0100\U000E01EFe\u2764\ufe0f"
	if got, want := OneLine(in, 100), "ab\u200dcde\u2764\ufe0f"; got != want {
		t.Errorf("got %+q, want %+q", got, want)
	}
}
