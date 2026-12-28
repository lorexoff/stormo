package model

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

const dirty = "a\x1b[2J\r\nnext: evil\u202e\u2028b\x00\u009b\x7f"

// fill puts hostile values everywhere, more of them than any limit.
func fill(t *testing.T, v reflect.Value, depth int) {
	many := 300
	if depth > 0 {
		many = 2
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(dirty + strings.Repeat("x", 1000))
	case reflect.Int:
		v.SetInt(-1)
	case reflect.Uint64:
		v.SetUint(1)
	case reflect.Float64:
		v.SetFloat(math.NaN())
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, v.Elem(), depth)
	case reflect.Struct:
		for i := range v.NumField() {
			fill(t, v.Field(i), depth)
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), many, many))
		for i := range many {
			fill(t, v.Index(i), depth+1)
		}
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		for i := range many {
			key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			key.SetString(fmt.Sprintf("%03d%s", i, dirty))
			fill(t, value, depth+1)
			v.SetMapIndex(key, value)
		}
	default:
		t.Fatalf("a kind that Clean may not know: %s", v.Type())
	}
}

func cleaned(t *testing.T, at string, v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		s := v.String()
		if len(s) > maxNodeText || !utf8.ValidString(s) || strings.ContainsAny(s, "\x1b\r\n\x00\u009b\x7f\u202e\u2028") {
			t.Errorf("%s: %d bytes %q", at, len(s), s)
		}
	case reflect.Int:
		if v.Int() < 0 {
			t.Errorf("%s: %d", at, v.Int())
		}
	case reflect.Float64:
		if f := v.Float(); math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
			t.Errorf("%s: %v", at, f)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			cleaned(t, at, v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			cleaned(t, at+"."+v.Type().Field(i).Name, v.Field(i))
		}
	case reflect.Slice:
		if v.Len() > maxNodeItems {
			t.Errorf("%s: %d items", at, v.Len())
		}
		for i := range v.Len() {
			cleaned(t, at, v.Index(i))
		}
	case reflect.Map:
		if v.Len() > maxNodeItems {
			t.Errorf("%s: %d items", at, v.Len())
		}
		for _, k := range v.MapKeys() {
			cleaned(t, at+" key", k)
			cleaned(t, at, v.MapIndex(k))
		}
	}
}

func TestEverythingANodeSaysIsBounded(t *testing.T) {
	var info NodeInfo
	fill(t, reflect.ValueOf(&info).Elem(), 0)
	before := info.OS[0]
	shared := info.OS
	info.Bound()
	cleaned(t, "NodeInfo", reflect.ValueOf(info))
	if len(info.OS) != maxOS {
		t.Errorf("%d systems", len(info.OS))
	}
	if shared[0] != before {
		t.Error("what the caller has was changed")
	}
	once := fmt.Sprint(info.OS, info.Tools, info.Secrets, info.Limits.Only)
	info.Bound()
	if again := fmt.Sprint(info.OS, info.Tools, info.Secrets, info.Limits.Only); again != once {
		t.Error("twice is not once")
	}
}

// To cut the list of a node, or to drop it, would let in who was kept out.
func TestTheListOfANodeNeverOpens(t *testing.T) {
	bound := func(only []string) []string {
		i := NodeInfo{Limits: NodeLimits{Only: only}}
		i.Bound()
		return i.Limits.Only
	}
	most := slices.Repeat([]string{"ana"}, MaxOnly)
	for _, fine := range [][]string{nil, {"ana", "bob.agent"}, most} {
		if got := bound(fine); !slices.Equal(got, fine) {
			t.Errorf("%q became %q", fine, got)
		}
	}
	for _, wrong := range [][]string{append(slices.Clone(most), "bob"), {"ana", dirty}, {""}, {"ana\n"}, {strings.Repeat("a", 64)}} {
		got := bound(wrong)
		if !slices.Equal(got, []string{InvalidList}) || !slices.Equal(bound(got), got) {
			t.Errorf("%q became %q", wrong, got)
		}
		for _, who := range []string{"ana", "bob", LocalAccess} {
			if (NodeLimits{Only: got}).Refuses(who) == "" {
				t.Errorf("%q: %s is let in", wrong, who)
			}
		}
	}
}

// An agent that cannot look for commands is told from one that was asked for none.
func TestCommandsMissingOrEmpty(t *testing.T) {
	for text, want := range map[string]string{`{}`: "", `{"commands":null}`: "", `{"commands":{}}`: `"commands":{}`,
		`{"commands":{"a":true,"b":false}}`: `"commands":{"a":true,"b":false}`} {
		var info NodeInfo
		if err := json.Unmarshal([]byte(text), &info); err != nil {
			t.Fatal(err)
		}
		info.Bound()
		b, err := json.Marshal(info)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(b); want == "" && strings.Contains(got, "commands") || !strings.Contains(got, want) {
			t.Errorf("%s became %s", text, got)
		}
	}
}
