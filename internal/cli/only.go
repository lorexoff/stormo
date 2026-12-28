package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// onlyFlag is a flag for whose jobs a computer takes.
func onlyFlag(only *[]string) *heardFlag {
	return &heardFlag{set: func(s string) (err error) {
		*only, err = tlsid.ParseOnly(s)
		return err
	}}
}

// whoseJobs says whose jobs this computer takes.
func whoseJobs(only []string) string {
	if len(only) == 0 {
		return "this computer runs the jobs of everybody"
	}
	return "this computer runs only the jobs of " + strings.Join(only, ", ")
}

// besideCoordinator reports whether this home has a common node and the data of a
// coordinator. A job can read the files of its user, and the token of an
// administrator is among them.
func (a *App) besideCoordinator() bool {
	if _, found := a.coordinatorAccess(); !found {
		return false
	}
	cfg, err := a.nodeConfig()
	return err == nil && len(cfg.Only) == 0
}

// ownCoordinator is how the owner of the coordinator of this home connects to it.
func (a *App) ownCoordinator() (userConfig, error) {
	file, _ := a.coordinatorAccess()
	b, err := readPrivate(file)
	if err != nil {
		return userConfig{}, err
	}
	access, err := tlsid.ParseAccess(string(b))
	return userConfig{Coordinator: coordinatorOf(access), Fingerprint: access.Fingerprint, Token: access.Secret}, err
}

func sameCoordinator(a, b userConfig) bool {
	return a.Fingerprint == b.Fingerprint && (a.Fingerprint != "" || a.Coordinator == b.Coordinator)
}

// otherSenders asks the coordinator of this home, with its own access, who else
// than local can send jobs. This user may be a client of another one.
func (a *App) otherSenders(ctx context.Context) ([]string, error) {
	cfg, err := a.ownCoordinator()
	if err != nil {
		return nil, err
	}
	c, err := a.newClient(cfg, "the data directory")
	if err != nil {
		return nil, err
	}
	var list api.TokenList
	if err := c.call(ctx, doctorLimit, "GET", "/v1/tokens", nil, &list); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(senders(list, model.RoleUser), func(person string) bool { return person == model.LocalAccess }), nil
}

// sender is the person whose jobs this home sends to its own coordinator: with
// another name in the list they would stop.
func (a *App) sender(ctx context.Context) string {
	own, err := a.ownCoordinator()
	if err != nil {
		return model.LocalAccess
	}
	cfg, err := a.loadConfig()
	if err != nil || !sameCoordinator(cfg, own) {
		return model.LocalAccess
	}
	c, err := a.newClient(cfg, a.configPath())
	if err != nil {
		return model.LocalAccess
	}
	var st api.Status
	if c.call(ctx, doctorLimit, "GET", "/v1/status", nil, &st) != nil || st.Access == nil || !config.ValidName(model.Person(st.Access.Name)) {
		return model.LocalAccess
	}
	return model.Person(st.Access.Name)
}

func (a *App) warnOpen(me string) {
	a.notice("if somebody else can send jobs (see: stormo token list), those that run here can make them administrator of the coordinator "+
		"on this computer. To take only the jobs you send as %s: stormo agent only %s", me, me)
}

// warnOnceKnown is for the start of an agent: it warns if somebody else can send
// jobs, or if the coordinator refuses to say it. One that does not answer may be
// starting too: until it does nobody sends any.
func (a *App) warnOnceKnown(ctx context.Context) {
	for pause := a.poll; a.besideCoordinator(); pause = min(2*pause, time.Minute) {
		others, err := a.otherSenders(ctx)
		if err != nil && exitCode(err) == model.ExitInfra && sleep(ctx, pause) {
			continue
		}
		if err == nil && len(others) == 0 || ctx.Err() != nil {
			return
		}
		if me := a.sender(ctx); ctx.Err() == nil {
			a.warnOpen(me)
		}
		return
	}
}

// lockChoice keeps "stormo agent only" and a join from writing over each other.
func (a *App) lockChoice() (unlock func(), err error) {
	unlock, err = platform.TryLock(filepath.Join(a.Home, "agent", "config.lock"))
	if errors.Is(err, platform.ErrLocked) {
		err = errors.New("another command is changing what this computer is as a node: run this again when it has ended")
	}
	return unlock, err
}

// nodeNameFile keeps the name this computer joined with, only to be shown.
func (a *App) nodeNameFile() string { return filepath.Join(a.Home, "agent", "name") }

func (a *App) nodeName() string {
	b, _ := nowait.ReadFile(a.nodeNameFile())
	if name := strings.TrimSpace(string(b)); config.ValidName(name) {
		return name
	}
	return "<name>"
}

// agentOnly shows or changes whose jobs this computer takes. A running agent reads
// the file again by itself.
func (a *App) agentOnly(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	common := fl.Bool("common", false, "")
	n := 0
	if slices.ContainsFunc(args, func(arg string) bool { return !strings.HasPrefix(arg, "-") }) {
		n = 1
	}
	pos, code, done := a.parse(fl, args, n)
	if done {
		return code
	}
	var only []string
	if n == 1 {
		var err error
		if only, err = tlsid.ParseOnly(pos[0]); err != nil {
			return a.wrongUsage(err.Error(), help(name))
		}
		if *common {
			return a.wrongUsage("names and --common exclude each other", help(name))
		}
	}
	cfg, err := a.nodeConfig()
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	if n == 1 || *common {
		unlock, err := a.lockChoice()
		if err != nil {
			return a.fail(model.ExitConfig, err)
		}
		defer unlock()
		if cfg, err = a.nodeConfig(); err != nil { // a join may have ended meanwhile
			return a.fail(model.ExitConfig, err)
		}
		before := cfg.Only
		if err := writeOnly(a.agentConfigPath(), only); err != nil {
			return a.fail(model.ExitConfig, err)
		}
		if cfg, err = a.nodeConfig(); err != nil {
			return a.fail(model.ExitConfig, err)
		}
		if model.Widens(before, cfg.Only) {
			a.notice("it lets in somebody new: within a minute this node stops getting jobs; when \"stormo status\" says draining, "+
				"an administrator runs: stormo node resume %s", a.nodeName())
		}
		if a.besideCoordinator() {
			if others, err := a.otherSenders(ctx); err != nil || len(others) > 0 {
				a.warnOpen(a.sender(ctx))
			}
		}
	}
	_, _ = fmt.Fprintln(a.Stdout, whoseJobs(cfg.Only))
	return model.ExitOK
}

// writeOnly changes the list in the configuration of the agent and leaves the
// rest, with its comments, as the user wrote it.
func writeOnly(path string, only []string) error {
	b, err := readPrivate(path)
	if err != nil {
		return err
	}
	text, err := withOnly(b, only)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return archive.WriteAtomic(path, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, text)
		return err
	})
}

// withOnly returns the text of a configuration with another list, and nothing else
// changed: a result that says anything but that is not returned.
func withOnly(text []byte, only []string) (string, error) {
	byHand := errors.New("cannot change the list in this file: write it there by hand, as only: [ana, bob]")
	var doc yaml.Node
	want := map[string]any{}
	if yaml.Unmarshal(text, &doc) != nil || yaml.Unmarshal(text, &want) != nil || len(doc.Content) != 1 {
		return "", byHand
	}
	lines := strings.SplitAfter(strings.TrimSuffix(string(text), "\n")+"\n", "\n")
	from, to := len(lines)-1, len(lines)-1 // the lines of the list
	keys := doc.Content[0].Content
	// A new one goes before the token, see agentConfig, and before its comment.
	for i := 0; i+1 < len(keys); i += 2 {
		if keys[i].Value == "token" {
			from = keys[i].Line - 1
			for from > 0 && strings.HasPrefix(lines[from-1], "#") {
				from--
			}
			to = from
		}
	}
	for i := 0; i+1 < len(keys); i += 2 {
		if keys[i].Value == "only" {
			from, to = keys[i].Line-1, keys[i+1].Line
			for _, name := range keys[i+1].Content {
				to = max(to, name.Line)
			}
		}
	}
	line := ""
	delete(want, "only")
	if len(only) > 0 {
		var words []string
		var list []any
		for _, name := range only {
			word, _ := yaml.Marshal(name) // with quotes for one like 123
			words, list = append(words, strings.TrimSpace(string(word))), append(list, name)
		}
		line = "only: [" + strings.Join(words, ", ") + "]\n"
		want["only"] = list
	}
	// A closing bracket can be on a line of its own, about which the parser is silent.
	for ; to < len(lines); to++ {
		out := strings.Join(lines[:from], "") + line + strings.Join(lines[to:], "")
		got := map[string]any{}
		if yaml.Unmarshal([]byte(out), &got) == nil && reflect.DeepEqual(got, want) {
			return out, nil
		}
	}
	return "", byHand
}

// listAtJoin decides whose jobs a computer takes once it has joined: what was
// typed, else what is written here already, by a join that did not end too, else
// what the access string proposes. So joining again never opens a computer, and what
// cannot be read, or says two things, is for its owner to solve.
func listAtJoin(typed, proposed []string, files ...string) ([]string, error) {
	if len(typed) > 0 {
		return typed, nil
	}
	var here []string
	for _, file := range files {
		cfg, err := loadAgentConfig(file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil && (len(cfg.Only) == 0 || cfg.Token == ""): // without the token the list can be cut too
			return nil, fmt.Errorf("cannot tell whose jobs this computer takes: %w; correct that file, or say it with --only NAMES, "+
				"or delete the file if the computer is for everybody", err)
		case len(here) > 0 && len(cfg.Only) > 0 && !slices.Equal(here, cfg.Only):
			return nil, fmt.Errorf("this computer takes the jobs of %s, and a join that did not end was for those of %s: say which with --only NAMES",
				strings.Join(here, ", "), strings.Join(cfg.Only, ", "))
		case len(cfg.Only) > 0:
			here = cfg.Only
		}
	}
	if len(here) == 0 {
		return proposed, nil
	}
	if len(proposed) > 0 && !slices.Equal(here, proposed) {
		return nil, fmt.Errorf("this computer takes only the jobs of %s, and the access string is for those of %s: nothing has changed; "+
			"to choose, add --only %s or --only %s", strings.Join(here, ", "), strings.Join(proposed, ", "),
			strings.Join(here, ","), strings.Join(proposed, ","))
	}
	return here, nil
}

// senders lists the persons with a valid access that allows at least a role.
func senders(list api.TokenList, least model.Role) (persons []string) {
	for _, t := range list.Tokens {
		if t.State == model.AccessValid && t.Role.Allows(least) {
			persons = append(persons, plain(model.Person(t.Name)))
		}
	}
	slices.Sort(persons)
	return slices.Compact(persons)
}

// listToEnroll decides whose jobs a new node takes when nobody said it. A person
// alone is not asked: the jobs of everybody are their own.
func (a *App) listToEnroll(ctx context.Context, c *client, node string, replace bool, again []string) (only []string, code int, done bool) {
	stop := func(err error) ([]string, int, bool) { return nil, a.fail(exitCode(err), err), true }
	if replace {
		var st api.Status
		if err := c.call(ctx, callLimit, "GET", "/v1/status", nil, &st); err != nil {
			return stop(err)
		}
		for _, n := range st.Nodes {
			if n.ID == node && len(n.Info.Limits.Only) > 0 {
				only, err := tlsid.ParseOnly(strings.Join(n.Info.Limits.Only, ","))
				if err != nil {
					return stop(&refusal{code: model.ExitConfig, message: "the present list of " + node + " cannot be used: add --only NAMES"})
				}
				return only, 0, false
			}
		}
	}
	why := ""
	var list api.TokenList
	switch err := c.call(ctx, callLimit, "GET", "/v1/tokens", nil, &list); {
	case err != nil && (exitCode(err) == model.ExitInfra || needsAccess(err)):
		return stop(err) // it would not make the string either
	case err != nil:
		why = fmt.Sprintf("the list of who can send jobs cannot be had (%v)", err)
	default:
		persons := senders(list, model.RoleUser)
		if len(persons) < 2 {
			return nil, 0, false
		}
		why = "more than one person can send jobs (" + strings.Join(persons, ", ") + ")"
	}
	again = append([]string{"stormo", "node", "enroll", node}, again...)
	return stop(&refusal{code: model.ExitConfig, message: fmt.Sprintf("%s: say whose jobs %s takes\nof some people only: %s\nof everybody: %s", why, node,
		shellLine(append(slices.Clone(again), "--only", "NAMES")...), shellLine(append(slices.Clone(again), "--common")...))})
}
