package service

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// unitText escapes what systemd reads in a value: % starts a specifier.
func unitText(v string) string { return strings.ReplaceAll(v, "%", "%%") }

// unitWord is a quoted word, with C escapes inside.
func unitWord(v string) string {
	return `"` + unitText(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v)) + `"`
}

// unit restarts the program only after a failure, for as long as it takes. On
// stop only Stormo gets the signal: it ends its jobs itself.
func unit(s Spec) ([]byte, error) {
	if strings.ContainsAny(s.Program, `"'\`) {
		return nil, fmt.Errorf("systemd cannot run a program with a quote or a backslash in its path: %s", s.Program)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=Stormo %s\nStartLimitIntervalSec=0\n\n[Service]\n", s.Role)
	// ":" keeps $ as it is.
	b.WriteString("ExecStart=:")
	for i, arg := range append([]string{s.Program, s.Role}, s.Args...) {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString(unitWord(arg))
	}
	b.WriteString("\n")
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		fmt.Fprintf(&b, "Environment=%s\n", unitWord(k+"="+s.Env[k]))
	}
	// Not quoted: the path is the rest of the line.
	fmt.Fprintf(&b, "StandardOutput=append:%s\nStandardError=append:%s\n", unitText(s.Log), unitText(s.Log))
	fmt.Fprintf(&b, "Restart=on-failure\nRestartSec=%d\nTimeoutStopSec=%d\nKillMode=mixed\n", waitSeconds, stopSeconds)
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String()), nil
}

func (m Manager) restart(ctx context.Context, role string) error {
	for _, args := range [][]string{{"daemon-reload"}, {"enable", m.Name(role)}, {"restart", m.Name(role)}} {
		if _, err := run(ctx, "systemctl", append([]string{"--user"}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// Lingers says whether the services of this user run without a session, which
// is also what starts them at boot. Only systemd has the question.
func (m Manager) Lingers(ctx context.Context) bool {
	out, err := run(ctx, "loginctl", "show-user", strconv.Itoa(m.UID), "--property=Linger", "--value")
	return err == nil && strings.TrimSpace(out) == "yes"
}
