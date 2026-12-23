package mask

import (
	"strings"
	"testing"
)

// A secret inside another, or overlapping it, leaves nothing in clear,
// whatever the order and however the stream is cut.
func TestEveryByteOfEveryValueIsHidden(t *testing.T) {
	for _, c := range []struct {
		values   []string
		in, want string
	}{
		{[]string{"abc", "abcdef"}, "x abcdef y", "x *** y"},
		{[]string{"abcdef", "cde"}, "x abcdef y", "x *** y"},
		{[]string{"abc", "bcdef"}, "x abcdef y", "x *** y"},
		{[]string{"secret"}, "secretsecret.", "******."},
		{[]string{"aa"}, "aaaaa", "***"},
		{[]string{""}, "abc", "abc"},
		{nil, "abc", "abc"},
	} {
		if got := String(c.in, c.values); got != c.want {
			t.Errorf("%q in %q: %q, want %q", c.values, c.in, got, c.want)
		}
		for size := 1; size <= len(c.in); size++ {
			var out strings.Builder
			w := Writer(&out, c.values)
			for in := c.in; in != ""; in = in[min(size, len(in)):] {
				if _, err := w.Write([]byte(in[:min(size, len(in))])); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if out.String() != c.want {
				t.Errorf("%q in %q by %d: %q, want %q", c.values, c.in, size, out.String(), c.want)
			}
		}
	}
}

// Only what can be the start of a value is kept back: the lines of commands that
// write at the same time stay whole.
func TestWholeLinesAreNotKeptBack(t *testing.T) {
	var out strings.Builder
	w := Writer(&out, []string{"secret-value", "another"})
	for in, want := range map[string]string{"passed\n": "passed\n", "x sec": "x "} {
		out.Reset()
		if _, err := w.Write([]byte(in)); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Errorf("after %q: %q, want %q", in, out.String(), want)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A value is often written encoded, in a URL, a header or a dump.
func TestFormsOfAValueAreHidden(t *testing.T) {
	const value = "p&ss/w\"rd<1>'+ é!\n2"
	forms := Forms([]string{value, ""})
	for name, in := range map[string]string{
		"as it is":           value,
		"query":              "p%26ss%2Fw%22rd%3C1%3E%27%2B+%C3%A9%21%0A2",
		"path":               "p&ss%2Fw%22rd%3C1%3E%27+%20%C3%A9%21%0A2",
		"encodeURIComponent": "p%26ss%2Fw%22rd%3C1%3E'%2B%20%C3%A9!%0A2",
		"JSON":               `p&ss/w\"rd<1>'+ é!\n2`,
		"JSON of Go":         `p\u0026ss/w\"rd\u003c1\u003e'+ é!\n2`,
		"XML attribute":      "p&amp;ss/w&quot;rd&lt;1&gt;&apos;+ é!\n2",
		"XML text":           "p&amp;ss/w\"rd&lt;1&gt;'+ é!\n2",
		"XML of Go":          "p&amp;ss/w&#34;rd&lt;1&gt;&#39;+ é!&#xA;2",
		"Base64":             "cCZzcy93InJkPDE+Jysgw6khCjI=",
		"Base64 for URLs":    "cCZzcy93InJkPDE-Jysgw6khCjI",
	} {
		// The padding of Base64 stays.
		if got := strings.Replace(String("x "+in+" y", forms), "***=", "***", 1); got != "x *** y" {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := Forms([]string{"abc"}); len(got) != 2 {
		t.Errorf("a plain value has the forms %q", got)
	}
}
