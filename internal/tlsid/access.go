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
// reads it: a proposal, because the node decides.
type Access struct{ Host, Fingerprint, Node, Secret, Only string }

// String is stormo://<host:port>/<node>?fp=<hex>&only=<names>#<secret>.
func (a Access) String() string {
	u := url.URL{Scheme: "stormo", Host: a.Host, Path: "/" + a.Node, Fragment: a.Secret}
	var query []string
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
		if key != "fp" && key != "only" || len(values) > 1 {
			err = errors.New("unknown")
		}
	}
	if err != nil {
		return Access{}, errors.New("the access string has unknown parameters: it may need a newer stormo")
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

// CheckHost reports whether s is a host:port that others can connect to.
func CheckHost(s string) error {
	host, port, err := net.SplitHostPort(s)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if ip := net.ParseIP(host); err != nil || portErr != nil || n == 0 || host == "" || ip != nil && ip.IsUnspecified() ||
		strings.ContainsAny(host, "/?#@ ") {
		return errors.New("it must be host:port, with the name or address that other machines use")
	}
	return nil
}
