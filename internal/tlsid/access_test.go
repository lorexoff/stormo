package tlsid

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccessRoundTrip(t *testing.T) {
	fingerprint := "sha256:" + strings.Repeat("0f", 32)
	for _, a := range []Access{
		{"192.0.2.1:7711", fingerprint, "", "abc", "", ""},
		{"192.0.2.1:7711", fingerprint, "n1", "abc", "", ""},
		{"192.0.2.1:7711", fingerprint, "n1", "abc", "ana,bob.2", ""},
		{"build.example.com:443", "", "n1", "abc", "ana", ""},
		{"build.example.com:443", "", "", "abc", "", ""},
		{"[2001:db8::1]:7711", fingerprint, "n1", "abc", "", ""},
		{"[fe80::1%en0]:7711", fingerprint, "n1", "abc", "", ""},
		{"192.0.2.1:7711", fingerprint, "", "abc", "", "build.local:7711"},
		{"192.0.2.1:7711", fingerprint, "n1", "abc", "ana", "build.local:7711,[fe80::1%en0]:7711,[2001:db8::1]:1"},
		{"build.example.com:443", "", "", "abc", "", "bücher.example:443"},
		{"h:1", fingerprint, "", `a#b?c%2F/d&e"+é`, "", ""}, // users can choose their API token
	} {
		got, err := ParseAccess(" " + a.String() + "\n")
		if err != nil || got != a {
			t.Errorf("%s: %+v, %v", a, got, err)
		}
	}
	want := "stormo://192.0.2.1:7711/n1?fp=" + fingerprint[7:] + "#abc"
	if got := (Access{"192.0.2.1:7711", fingerprint, "n1", "abc", "", ""}).String(); got != want {
		t.Errorf("got %s", got)
	}
	want = "stormo://192.0.2.1:7711/n1?fp=" + fingerprint[7:] + "&only=ana,bob#abc"
	if got := (Access{"192.0.2.1:7711", fingerprint, "n1", "abc", "ana,bob", ""}).String(); got != want {
		t.Errorf("got %s", got)
	}
	also := "stormo://192.0.2.1:7711/?also=b:7711,c:7711&fp=" + fingerprint[7:] + "#abc"
	if got := (Access{"192.0.2.1:7711", fingerprint, "", "abc", "", "b:7711,c:7711"}).String(); got != also {
		t.Errorf("got %s", got)
	}
	if a, err := ParseAccess(strings.Replace(also, "b:7711,", "b:7711,192.0.2.1:7711,b:7711,", 1)); err != nil || a.Also != "b:7711,c:7711" {
		t.Errorf("%+v, %v", a, err)
	}
	if a, err := ParseAccess(strings.Replace(want, "ana,bob", "bob,ana,bob", 1)); err != nil || a.Only != "ana,bob" {
		t.Errorf("%+v, %v", a, err)
	}
}

// A longer list is one that no coordinator takes.
func TestOnlyHasAHundredNamesAtMost(t *testing.T) {
	names := []string{}
	for i := range 100 {
		names = append(names, fmt.Sprintf("ana%d", i))
	}
	if got, err := ParseOnly(strings.Join(names, ",") + ",ana0"); err != nil || len(got) != 100 {
		t.Errorf("%d names, %v", len(got), err)
	}
	if _, err := ParseOnly(strings.Join(names, ",") + ",bob"); err == nil || !strings.Contains(err.Error(), "100") {
		t.Errorf("101 names: %v", err)
	}
}

func TestParseHosts(t *testing.T) {
	for s, want := range map[string]string{
		"a:1": "a:1", "b:1,a:1,b:1,[::1]:2": "b:1 a:1 [::1]:2", "a:1,a:2,a:3,a:4,a:5,a:6,a:7,a:8,a:1": "a:1 a:2 a:3 a:4 a:5 a:6 a:7 a:8",
	} {
		if got, err := ParseHosts(s); err != nil || strings.Join(got, " ") != want {
			t.Errorf("%s: %q, %v", s, got, err)
		}
	}
	for s, want := range map[string]string{
		"a":                                   CheckHost("a").Error(), // one alone has the text it always had
		"a:1,b":                               `"b": it must be host:port`,
		"a:1, b:1":                            `" b:1": it must be host:port`,
		"a:1,":                                `"": it must be host:port`,
		"\u202ea:1":                           "it must be host:port",
		strings.Repeat("a", 254) + ":1":       "it must be host:port",
		"a:1,a:2,a:3,a:4,a:5,a:6,a:7,a:8,a:9": "9 addresses, and 8 is the most",
	} {
		if got, err := ParseHosts(s); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: %q, %v", s, got, err)
		}
	}
}

func TestParseAccessNeverRepeatsTheSecret(t *testing.T) {
	const secret = "s3cr3t"
	fp := "?fp=" + strings.Repeat("0f", 32)
	for _, s := range []string{
		"", secret, "https://h:1/" + fp + "#" + secret, "stormo://h:1/" + fp, "stormo://h:1/" + fp + "#",
		"stormo://h/" + fp + "#" + secret, "stormo://h:/" + fp + "#" + secret, "stormo://:1/" + fp + "#" + secret,
		"stormo://h:0/" + fp + "#" + secret, "stormo://h:65536/" + fp + "#" + secret, "stormo://h:x/" + fp + "#" + secret,
		"stormo://0.0.0.0:1/" + fp + "#" + secret, "stormo://[::]:1/" + fp + "#" + secret,
		"stormo://u:" + secret + "@h:1/" + fp + "#x", "stormo://h:1/a/b" + fp + "#" + secret, "stormo://h:1/../x" + fp + "#" + secret,
		"stormo://h:1/?fp=12#" + secret, "stormo://h:1/?fp=#" + secret, "stormo://h:1/" + fp + "&x=1#" + secret,
		"stormo://h:1/" + fp + "&fp=1#" + secret, "stormo://h:1/?fp=%zz#" + secret, "stormo://h:1/" + fp + "#" + secret + "%0A",
		"stormo://h:1/" + fp + "#" + secret + "%20x", "stormo://h:1/" + fp + "#" + secret + "%zz", "stormo://h:1/" + fp + "#" + secret + "\x01",
		// Whose jobs a node takes: in the string of a node, once, valid names.
		"stormo://h:1/" + fp + "&only=ana#" + secret, "stormo://h:1/n1" + fp + "&only=#" + secret, "stormo://h:1/n1" + fp + "&only=ana,#" + secret,
		"stormo://h:1/n1" + fp + "&only=Ana#" + secret, "stormo://h:1/n1" + fp + "&only=ana&only=bob#" + secret, "stormo://h:1/n1" + fp + "&onlyx=ana#" + secret,
		// Other addresses: once, each one usable, not too many.
		"stormo://h:1/" + fp + "&also=#" + secret, "stormo://h:1/" + fp + "&also=" + secret + "#x", "stormo://h:1/" + fp + "&also=b:1,#" + secret,
		"stormo://h:1/" + fp + "&also=b:1&also=c:1#" + secret, "stormo://h:1/" + fp + "&also=0.0.0.0:1#" + secret, "stormo://h:1/" + fp + "&also=u:" + secret + "@b:1#x",
		"stormo://h:1/" + fp + "&also=b%0A:1#" + secret, "stormo://h:1/" + fp + "&also=b%1B[2J:1#" + secret, "stormo://h:1/" + fp + "&also=https://b:1#" + secret,
		"stormo://h:1/" + fp + "&also=b:1,b:2,b:3,b:4,b:5,b:6,b:7,b:8#" + secret,
	} {
		a, err := ParseAccess(s)
		if err == nil {
			t.Errorf("%q accepted: %+v", s, a)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("the secret is in %q", err)
		}
	}
}
