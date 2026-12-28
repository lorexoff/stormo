package platform

import (
	"context"
	"net"
	"runtime"
	"slices"
	"strings"
	"time"
)

// virtual is how the interfaces of containers and virtual machines start: their
// addresses lead nowhere from another computer.
var virtual = []string{"docker", "br-", "veth", "virbr", "bridge", "vmnet"}

// LocalHosts returns the name and the addresses at which other computers of its
// networks can reach this one.
func LocalHosts(ctx context.Context) []string {
	var hosts []string
	if runtime.GOOS == "darwin" {
		// Not the host name, which can come from DHCP and change.
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		name, _, err := output(ctx, "scutil", "--get", "LocalHostName")
		if name = strings.TrimSpace(name); err == nil && name != "" {
			hosts = append(hosts, name+".local")
		}
	}
	interfaces, _ := net.Interfaces() // without them there is the name, or nothing
	for _, i := range interfaces {
		addresses, _ := i.Addrs()
		hosts = append(hosts, reachable(i, addresses)...)
	}
	return hosts
}

// reachable returns the IPv4 addresses of an interface that others can use. IPv6
// ones change every day: who wants one gives it in --url.
func reachable(i net.Interface, addresses []net.Addr) []string {
	if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 ||
		slices.ContainsFunc(virtual, func(prefix string) bool { return strings.HasPrefix(i.Name, prefix) }) {
		return nil
	}
	var hosts []string
	for _, a := range addresses {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			hosts = append(hosts, n.IP.String())
		}
	}
	return hosts
}
