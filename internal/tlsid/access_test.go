package tlsid

import (
	"strings"
	"testing"
)

func TestAccessRoundTrip(t *testing.T) {
	fingerprint := "sha256:" + strings.Repeat("0f", 32)
	for _, a := range []Access{
		{"192.0.2.1:7711", fingerprint, "", "abc"},
		{"192.0.2.1:7711", fingerprint, "n1", "abc"},
		{"build.example.com:443", "", "", "abc"},
		{"[2001:db8::1]:7711", fingerprint, "n1", "abc"},
		{"[fe80::1%en0]:7711", fingerprint, "n1", "abc"},
		{"h:1", fingerprint, "", `a#b?c%2F/d&e"+é`}, // users can choose their API token
	} {
		got, err := ParseAccess(" " + a.String() + "\n")
		if err != nil || got != a {
			t.Errorf("%s: %+v, %v", a, got, err)
		}
	}
	want := "stormo://192.0.2.1:7711/n1?fp=" + fingerprint[7:] + "#abc"
	if got := (Access{"192.0.2.1:7711", fingerprint, "n1", "abc"}).String(); got != want {
		t.Errorf("got %s", got)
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
	} {
		a, err := ParseAccess(s)
		if err == nil {
			t.Errorf("%q accepted: %+v", s, a)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("the secret is in %q", err)
		}
	}
}
