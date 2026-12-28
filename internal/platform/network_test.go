package platform

import (
	"net"
	"slices"
	"testing"
)

func TestReachable(t *testing.T) {
	ips := []net.Addr{
		&net.IPNet{IP: net.ParseIP("192.0.2.10")}, &net.IPNet{IP: net.ParseIP("169.254.1.1")},
		&net.IPNet{IP: net.ParseIP("127.0.0.1")}, &net.IPNet{IP: net.ParseIP("2001:db8::1")},
		&net.IPNet{IP: net.ParseIP("100.64.0.1")},
	}
	up := func(name string) net.Interface { return net.Interface{Name: name, Flags: net.FlagUp} }
	for _, name := range []string{"en0", "eth0", "utun3", "wg0"} {
		if got := reachable(up(name), ips); !slices.Equal(got, []string{"192.0.2.10", "100.64.0.1"}) {
			t.Errorf("%s: %v", name, got)
		}
	}
	for _, i := range []net.Interface{
		up("docker0"), up("br-1a2b"), up("veth9"), up("virbr0"), up("bridge100"), up("vmnet8"),
		{Name: "en1"}, {Name: "lo0", Flags: net.FlagUp | net.FlagLoopback},
	} {
		if got := reachable(i, ips); got != nil {
			t.Errorf("%s: %v", i.Name, got)
		}
	}
}
