package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"
)

// plist restarts the program only after a failure, and leaves it time to stop.
func (m Manager) plist(s Spec) []byte {
	var b bytes.Buffer
	str := func(indent, v string) {
		b.WriteString(indent + "<string>")
		_ = xml.EscapeText(&b, []byte(v)) // a Buffer does not fail
		b.WriteString("</string>\n")
	}
	key := func(indent, k string) {
		b.WriteString(indent + "<key>")
		_ = xml.EscapeText(&b, []byte(k))
		b.WriteString("</key>\n")
	}
	b.WriteString(xml.Header +
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` +
		"\n<plist version=\"1.0\">\n<dict>\n")
	key("\t", "Label")
	str("\t", m.Name(s.Role))
	key("\t", "ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, arg := range append([]string{s.Program, s.Role}, s.Args...) {
		str("\t\t", arg)
	}
	b.WriteString("\t</array>\n")
	key("\t", "EnvironmentVariables")
	b.WriteString("\t<dict>\n")
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		key("\t\t", k)
		str("\t\t", s.Env[k])
	}
	b.WriteString("\t</dict>\n")
	key("\t", "WorkingDirectory")
	str("\t", m.UserHome)
	if s.Role == "agent" {
		// Without it launchd slows down CPU and disk: the jobs build and test.
		key("\t", "ProcessType")
		str("\t", "Interactive")
	}
	key("\t", "RunAtLoad")
	b.WriteString("\t<true/>\n")
	key("\t", "KeepAlive")
	b.WriteString("\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t</dict>\n")
	key("\t", "ThrottleInterval")
	fmt.Fprintf(&b, "\t<integer>%d</integer>\n", waitSeconds)
	key("\t", "ExitTimeOut")
	fmt.Fprintf(&b, "\t<integer>%d</integer>\n", stopSeconds)
	key("\t", "StandardOutPath")
	str("\t", s.Log)
	key("\t", "StandardErrorPath")
	str("\t", s.Log)
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

func (m Manager) domain() string { return "gui/" + strconv.Itoa(m.UID) }

func (m Manager) target(role string) string { return m.domain() + "/" + m.Name(role) }

// bootout unloads the service and waits until it is gone: loading it again while
// it is still stopping fails.
func (m Manager) bootout(ctx context.Context, role string) error {
	// It fails when nothing is loaded: print tells.
	_, failed := run(ctx, "launchctl", "bootout", m.target(role))
	ctx, cancel := context.WithTimeout(ctx, (stopSeconds+10)*time.Second)
	defer cancel()
	for {
		if _, err := run(ctx, "launchctl", "print", m.target(role)); err != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s is still loaded: %w", m.Name(role), failed)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (m Manager) bootstrap(ctx context.Context, role string) error {
	if err := m.bootout(ctx, role); err != nil {
		return err
	}
	// Disabled by hand, it would refuse to load.
	if _, err := run(ctx, "launchctl", "enable", m.target(role)); err != nil {
		return m.noSession(ctx, err)
	}
	if _, err := run(ctx, "launchctl", "bootstrap", m.domain(), m.Path(role)); err != nil {
		return m.noSession(ctx, err)
	}
	_, err := run(ctx, "launchctl", "kickstart", m.target(role))
	return err
}

// noSession explains err if the domain of the user is not there: it appears at
// the first login on the screen, and not with SSH.
func (m Manager) noSession(ctx context.Context, err error) error {
	if _, missing := run(ctx, "launchctl", "print", m.domain()); missing == nil {
		return err
	}
	return fmt.Errorf("%w; this user has no graphical session: log in on the screen of that Mac once, then run this again", err)
}
