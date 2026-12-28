package tlsid

import (
	"fmt"
	"slices"
	"testing"
)

func TestTellable(t *testing.T) {
	got := Tellable([]string{"", "localhost:1", "a.LOCALHOST.:1", "127.0.0.2:1", "[::1]:1", "0.0.0.0:1", "224.0.0.1:1",
		"169.254.0.1:1", "[fe80::1]:1", "a,b:1", "host", "a:1", "a:1", "[2001:db8::1]:1"})
	if !slices.Equal(got, []string{"a:1", "[2001:db8::1]:1"}) {
		t.Errorf("%v", got)
	}
	var many []string
	for i := range 20 {
		many = append(many, fmt.Sprintf("host%d:1", i))
	}
	if got := Tellable(many); !slices.Equal(got, many[:MaxHosts]) {
		t.Errorf("%v", got)
	}
}
