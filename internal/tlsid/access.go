package tlsid

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// Access is all a machine needs to reach a coordinator. With a Node the secret
// is a one-time code that lets a node of that name join, without one it is an
// API token. Without a Fingerprint the coordinator has a certificate that the
// system trusts. Only, for a node, is whose jobs it should take, as ParseOnly
// reads it: a proposal, because the node decides. Also is where else to look for
// the coordinator, with commas as in ParseHosts, and without Host.
type Access struct{ Host, Fingerprint, Node, Secret, Only, Also string }

// String is stormo://<host:port>/<node>?also=<host:port>&fp=<hex>&only=<names>#<secret>.
func (a Access) String() string {
	u := url.URL{Scheme: "stormo", Host: a.Host, Path: "/" + a.Node, Fragment: a.Secret}
	var query []string
	if a.Also != "" {
		// Escaped for the zone and the brackets of an IPv6 address; these two can stay.
		query = append(query, "also="+strings.NewReplacer("%3A", ":", "%2C", ",").Replace(url.QueryEscape(a.Also)))
	}
	if a.Fingerprint != "" {
		query = append(query, "fp="+strings.TrimPrefix(a.Fingerprint, fingerprintPrefix))
	}
	if a.Only != "" {
		query = append(query, "only="+a.Only) // no name has a character to escape
	}
	u.RawQuery = strings.Join(query, "&")
	return u.String()
}

// ParseOnly reads the names of the accesses a node works for, with commas between
// them, and returns them sorted and each one once: two lists that mean the same
// are equal.
func ParseOnly(s string) ([]string, error) {
	names := strings.Split(s, ",")
	if slices.ContainsFunc(names, func(name string) bool { return !config.ValidName(name) }) {
		return nil, errors.New("not names of accesses with commas between them, such as ana,bob")
	}
	slices.Sort(names)
	if names = slices.Compact(names); len(names) > model.MaxOnly {
		return nil, fmt.Errorf("%d names, and %d is the most: a name such as ana stands for ana.agent and ana.2 too", len(names), model.MaxOnly)
	}
	return names, nil
}

// ParseAccess reads an access string, ignoring blanks around it. Its errors
// never repeat any of it, because it holds a secret.
func ParseAccess(s string) (Access, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Scheme != "stormo" || u.User != nil {
		return Access{}, errors.New("not an access string, which starts with stormo:// and has a secret at its end")
	}
	a := Access{Host: u.Host, Node: strings.TrimPrefix(u.Path, "/"), Secret: u.Fragment}
	if err := CheckHost(a.Host); err != nil {
		return Access{}, errors.New("the access string has no usable host:port")
	}
	if a.Node != "" && !config.ValidName(a.Node) {
		return Access{}, errors.New("the access string has an invalid node name")
	}
	query, err := url.ParseQuery(u.RawQuery)
	for key, values := range query {
		if key != "also" && key != "fp" && key != "only" || len(values) > 1 {
			err = errors.New("unknown")
		}
	}
	if err != nil {
		return Access{}, errors.New("the access string has unknown parameters: it may need a newer stormo")
	}
	if also, given := query["also"]; given {
		hosts, err := ParseHosts(a.Host + "," + also[0])
		if err != nil {
			return Access{}, errors.New("the access string has other addresses that cannot be used: copy all of it")
		}
		a.Also = strings.Join(hosts[1:], ",")
	}
	if fp, given := query["fp"]; given {
		a.Fingerprint = fingerprintPrefix + fp[0]
		if _, err := parseFingerprint(a.Fingerprint); err != nil {
			return Access{}, errors.New("the access string has an incomplete fingerprint: copy all of it")
		}
	}
	if only, given := query["only"]; given {
		names, err := ParseOnly(only[0])
		if err != nil || a.Node == "" {
			return Access{}, errors.New("the access string does not say well whose jobs the node takes: get another one with \"stormo node enroll <name>\"")
		}
		a.Only = strings.Join(names, ",")
	}
	if a.Secret == "" {
		return Access{}, errors.New("the access string has no secret after #: copy all of it")
	}
	if strings.ContainsFunc(a.Secret, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return Access{}, errors.New("the secret of the access string holds blanks or control characters")
	}
	return a, nil
}

// MaxHosts is how many addresses a coordinator can have.
const MaxHosts = 8

// ParseHosts reads the addresses of a coordinator, with commas between them, and
// returns each one once, in the order in which they are tried.
func ParseHosts(s string) ([]string, error) {
	var hosts []string
	all := strings.Split(s, ",")
	for _, host := range all {
		if err := CheckHost(host); err != nil {
			if len(all) > 1 {
				err = fmt.Errorf("%q: %w", host, err)
			}
			return nil, err
		}
		if !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	if len(hosts) > MaxHosts {
		return nil, fmt.Errorf("%d addresses, and %d is the most", len(hosts), MaxHosts)
	}
	return hosts, nil
}

// Tellable returns the addresses that a coordinator can tell others and that they
// can keep: MaxHosts at most, each once, none that means another machine wherever
// it is read, such as one of loopback.
func Tellable(all []string) []string {
	var hosts []string
	for _, s := range all {
		if len(hosts) == MaxHosts || CheckHost(s) != nil || slices.Contains(hosts, s) {
			continue
		}
		host, _, _ := net.SplitHostPort(s) // checked
		name := strings.ToLower(strings.TrimSuffix(host, "."))
		ip := net.ParseIP(host)
		if name == "localhost" || strings.HasSuffix(name, ".localhost") ||
			ip != nil && (ip.IsLoopback() || ip.IsMulticast() || ip.IsLinkLocalUnicast()) {
			continue
		}
		hosts = append(hosts, s)
	}
	return hosts
}

// CheckHost reports whether s is a host:port that others can connect to. It can come
// from another machine and go to a terminal or a header.
func CheckHost(s string) error {
	host, port, err := net.SplitHostPort(s)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if ip := net.ParseIP(host); err != nil || portErr != nil || n == 0 || host == "" || ip != nil && ip.IsUnspecified() ||
		len(s) > 255 || strings.ContainsAny(host, "/?#@ ,;\"'\\<>") ||
		strings.ContainsFunc(host, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return errors.New("it must be host:port, with the name or address that other machines use")
	}
	return nil
}
