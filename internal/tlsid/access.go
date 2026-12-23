package tlsid

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/lorexoff/stormo/internal/config"
)

// Access is all a machine needs to reach a coordinator. With a Node the secret
// is a one-time code that lets a node of that name join, without one it is an
// API token. Without a Fingerprint the coordinator has a certificate that the
// system trusts.
type Access struct{ Host, Fingerprint, Node, Secret string }

// String is stormo://<host:port>/<node>?fp=<hex>#<secret>.
func (a Access) String() string {
	u := url.URL{Scheme: "stormo", Host: a.Host, Path: "/" + a.Node, Fragment: a.Secret}
	if a.Fingerprint != "" {
		u.RawQuery = "fp=" + strings.TrimPrefix(a.Fingerprint, fingerprintPrefix)
	}
	return u.String()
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
	fp, given := query["fp"]
	switch {
	case err != nil || len(query) > 1 || len(query) == 1 && !given || len(fp) > 1:
		return Access{}, errors.New("the access string has unknown parameters: it may need a newer stormo")
	case given:
		a.Fingerprint = fingerprintPrefix + fp[0]
		if _, err := parseFingerprint(a.Fingerprint); err != nil {
			return Access{}, errors.New("the access string has an incomplete fingerprint: copy all of it")
		}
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
