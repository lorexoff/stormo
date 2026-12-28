package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/tlsid"
)

const accessSource = "the access string" // for messages, instead of a file

var accessString = regexp.MustCompile(`stormo://[^\s"]*`)

// withoutAccess drops access strings from a message about wrong arguments.
func withoutAccess(s string) string { return accessString.ReplaceAllString(s, "stormo://...") }

// access reads an access string from an argument, or a line of stdin for "-".
func (a *App) access(arg string) (tlsid.Access, error) {
	if arg == "-" {
		line, err := bufio.NewReader(io.LimitReader(a.Stdin, 64<<10)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return tlsid.Access{}, fmt.Errorf("read the access string: %w", err)
		}
		arg = line
	}
	return tlsid.ParseAccess(arg)
}

func coordinatorOf(access tlsid.Access) string {
	return (&url.URL{Scheme: "https", Host: access.Host}).String()
}

// writeYAML replaces a private file at once.
func writeYAML(path string, v any) error {
	b, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return archive.WriteAtomic(path, 0o600, func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
}

// connect saves how to reach a coordinator, once that has answered.
func (a *App) connect(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	replace := fl.Bool("replace", false, "")
	pos, code, done := a.parse(fl, args, 1)
	if done {
		return code
	}
	path := a.configPath()
	if _, err := os.Lstat(path); err == nil && !*replace {
		return a.fail(model.ExitConfig, fmt.Errorf("%s is there already: add --replace to connect to another coordinator", path))
	}
	access, err := a.access(pos[0])
	if err == nil && access.Node != "" {
		err = fmt.Errorf("this access string lets node %s join: use it there with \"stormo agent --join -\"", access.Node)
	}
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	cfg := userConfig{Coordinator: coordinatorOf(access), Fingerprint: access.Fingerprint, Token: access.Secret}
	var old userConfig
	switch err := readYAML(path, &old); {
	case err == nil:
		cfg.Fallback = old.Fallback
	case !errors.Is(err, fs.ErrNotExist):
		a.notice("the old configuration is replaced as a whole, its fallback included: %v", err)
	}
	c, err := a.newClient(cfg, accessSource)
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	// Nothing is written before the coordinator has answered.
	c.book.hold(access.Also)
	if err := c.call(ctx, callLimit, "GET", "/v1/status", nil, &api.Status{}); err != nil {
		return a.fail(exitCode(err), err)
	}
	if err := os.MkdirAll(a.Home, 0o700); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	if err := writeYAML(path, cfg); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	c.book.keep()
	a.notice("connected to %s, saved in %s", cfg.Coordinator, path)
	return model.ExitOK
}

func newToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // it never fails
	return hex.EncodeToString(b)
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// join makes this machine the node that an access string was made for, and
// returns its configuration. The token is made and saved here before its hash
// is sent, so that an exchange whose answer was lost can be repeated, also by
// another run of the command. It stays apart until the coordinator has accepted
// it: a refusal leaves alone what this machine was before. only is what was typed
// about whose jobs it takes, see listAtJoin.
func (a *App) join(ctx context.Context, base, arg string, only []string) (agentConfig, error) {
	var none agentConfig
	access, err := a.access(arg)
	if err == nil && access.Node == "" {
		err = errors.New("this access string is for clients: \"stormo connect\" takes it, and \"stormo node enroll <name>\" makes one for a node")
	}
	if err != nil {
		return none, err
	}
	spool := filepath.Join(base, "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		return none, err
	}
	// The lock of the agent: a running one would lose its registration.
	unlock, err := platform.TryLock(filepath.Join(spool, "lock"))
	if errors.Is(err, platform.ErrLocked) {
		return none, fmt.Errorf("another agent is using %s: stop it first%s", spool, a.stopService())
	}
	if err != nil {
		return none, err
	}
	defer unlock()
	settled, err := a.lockChoice()
	if err != nil {
		return none, err
	}
	defer settled()

	path, pending := filepath.Join(base, "config.yaml"), filepath.Join(base, joiningName)
	code := sum(access.Secret)
	if cfg, err := loadAgentConfig(path); err == nil && cfg.Code == code {
		// The same command again, as a service does. The file may say something else
		// by now, and it is the one that counts.
		if len(only) > 0 && !slices.Equal(only, cfg.Only) {
			return none, fmt.Errorf("this computer has joined already, and %s: to change that, stormo agent only %s; then start it without --join and --only",
				strings.TrimPrefix(whoseJobs(cfg.Only), "this computer "), strings.Join(only, ","))
		}
		return cfg, nil
	}
	var proposed []string
	if access.Only != "" {
		proposed = strings.Split(access.Only, ",")
	}
	if only, err = listAtJoin(only, proposed, path, pending); err != nil {
		return none, err
	}
	cfg, err := loadAgentConfig(pending)
	if err != nil || cfg.Code != code {
		cfg = agentConfig{Token: newToken(), Code: code}
	}
	cfg.Coordinator, cfg.Fingerprint, cfg.Only = coordinatorOf(access), access.Fingerprint, only
	if err := writeYAML(pending, cfg); err != nil {
		return none, err
	}
	c, err := a.newClient(userConfig{Coordinator: cfg.Coordinator, Fingerprint: cfg.Fingerprint}, accessSource)
	if err != nil {
		return none, err
	}
	c.useBook(a.nodeAddresses(cfg))
	c.book.hold(access.Also)
	for pause := a.poll; ; pause = min(2*pause, time.Minute) {
		err := c.call(ctx, callLimit, "POST", "/v1/agent/join", api.JoinRequest{Code: access.Secret, TokenHash: sum(cfg.Token)}, nil)
		if err == nil {
			break
		}
		// Only the coordinator can refuse a code. After any other failure the token
		// stays: it may be registered already.
		var no *refusal
		if errors.As(err, &no) && !no.foreign && no.code != model.ExitInfra {
			if no.status == http.StatusForbidden {
				_ = os.Remove(pending) // the next join replaces it
			}
			return none, err
		}
		if ctx.Err() == nil {
			a.notice("%v; trying again in %v (the code lasts 15 minutes from \"stormo node enroll\")", err, pause)
		}
		if !sleep(ctx, pause) {
			return none, &refusal{code: model.ExitInfra, message: "stopped before " + access.Node + " could join: the same command goes on from here"}
		}
	}
	if err := writeYAML(path, cfg); err != nil {
		return none, fmt.Errorf("%s has joined but this could not be saved, run the same command again: %w", access.Node, err)
	}
	_ = os.Remove(pending) // the next join replaces it
	c.book.keep()
	// Only to be shown.
	_ = os.WriteFile(a.nodeNameFile(), []byte(access.Node+"\n"), 0o600)
	a.notice("%s has joined %s", access.Node, cfg.Coordinator)
	return cfg, nil
}
