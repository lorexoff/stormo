package cli

import (
	"bufio"
	"bytes"
	"context"
	_ "embed" // the texts for agents
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mattn/go-isatty"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

var (
	//go:embed templates/instructions.md
	instructions string
	//go:embed templates/cursor.mdc
	cursorHeader string
)

const (
	markBegin   = "<!-- stormo:begin -->"
	markEnd     = "<!-- stormo:end -->"
	hookCommand = "stormo hook claude"
)

var agentFiles = map[string]string{"claude": "CLAUDE.md", "codex": "AGENTS.md", "cursor": ".cursor/rules/stormo.mdc"}

// change is a file of the project as it is and as init would leave it.
type change struct {
	name       string // relative to the project, links followed
	old, new   []byte
	mode       os.FileMode
	mustBeNew  bool
	shownWhole bool
}

func (a *App) init(_ context.Context, name string, args []string) int {
	fl := flags(name)
	write := fl.Bool("write", false, "")
	agent := fl.String("agent", "", "")
	hook := fl.Bool("hook", false, "")
	if _, code, done := a.parse(fl, args, 0); done {
		return code
	}
	if *agent != "" && agentFiles[*agent] == "" {
		return a.wrongUsage(fmt.Sprintf("unknown agent %q: write claude, codex or cursor", *agent), help(name))
	}
	if *hook && *agent != "claude" {
		return a.wrongUsage("--hook needs --agent claude", help(name))
	}

	dir := a.Cwd
	found, err := config.FindRoot(a.Cwd)
	switch {
	case err == nil && *agent == "":
		return a.fail(model.ExitConfig, fmt.Errorf("%s exists in %s: it is never overwritten; check it with stormo validate", config.ProjectFile, found))
	case err == nil:
		dir = found
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	defer root.Close()

	changes, err := plan(root, dir, *agent, *hook)
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	if len(changes) == 0 {
		a.notice("nothing to change")
		return model.ExitOK
	}
	for _, c := range changes {
		if c.shownWhole {
			_, _ = a.Stdout.Write(c.new)
		} else {
			_, _ = fmt.Fprintf(a.Stdout, "--- %s\n%s", c.name, diff(c.old, c.new))
		}
	}
	if !*write {
		if !a.terminal() {
			a.notice("nothing written: add --write to write it")
			return model.ExitOK
		}
		_, _ = fmt.Fprint(a.Stderr, "Write it? [y/N] ")
		line, _ := bufio.NewReader(a.Stdin).ReadString('\n')
		if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
			a.notice("nothing written")
			return model.ExitOK
		}
	}
	// An editor may have saved one of them while the question waited: all are
	// read again before any is written.
	for _, c := range changes {
		now, err := root.ReadFile(c.name)
		if !c.mustBeNew && (err != nil && !errors.Is(err, fs.ErrNotExist) || !bytes.Equal(now, c.old)) {
			return a.fail(model.ExitConfig, fmt.Errorf("%s changed in the meantime: nothing written, run the command again", c.name))
		}
	}
	for _, c := range changes {
		if err := c.write(root); err != nil {
			return a.fail(model.ExitConfig, fmt.Errorf("cannot write %s: %w", c.name, err))
		}
		a.notice("wrote %s", c.name)
	}
	return model.ExitOK
}

func (a *App) terminal() bool {
	if a.interactive != nil {
		return a.interactive()
	}
	f, ok := a.Stdin.(*os.File)
	return ok && isatty.IsTerminal(f.Fd())
}

// plan works out every change before any is made: one refusal writes nothing.
func plan(root *os.Root, dir, agent string, hook bool) ([]change, error) {
	if agent == "" {
		if _, err := root.Lstat(config.ProjectFile); !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s exists: it is never overwritten", config.ProjectFile)
		}
		text, err := propose(root, filepath.Base(dir))
		if err != nil {
			return nil, err
		}
		return []change{{name: config.ProjectFile, new: []byte(text), mode: 0o644, mustBeNew: true, shownWhole: true}}, nil
	}

	var out []change
	add := func(name string, edit func([]byte, bool) ([]byte, error)) error {
		name, err := follow(root, name)
		if err != nil {
			return err
		}
		c := change{name: name, mode: 0o644}
		info, err := root.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		case !info.Mode().IsRegular():
			return fmt.Errorf("%s is not a file", name)
		default:
			c.mode = info.Mode().Perm()
			if c.old, err = root.ReadFile(name); err != nil {
				return err
			}
		}
		if c.new, err = edit(c.old, info != nil); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if !bytes.Equal(c.old, c.new) {
			out = append(out, c)
		}
		return nil
	}
	err := add(agentFiles[agent], func(old []byte, exists bool) ([]byte, error) {
		text := strings.Replace(strings.TrimSuffix(instructions, "\n"), "{{jobs}}", jobList(dir), 1)
		if !exists {
			text += "\n"
			if agent == "cursor" {
				text = cursorHeader + text
			}
			return []byte(text), nil
		}
		return merge(old, text)
	})
	if err == nil && hook {
		err = add(".claude/settings.json", addHook)
	}
	return out, err
}

// follow resolves a link at name, which must stay inside the project; os.Root
// refuses the directories on the way that leave it.
func follow(root *os.Root, name string) (string, error) {
	for range 8 {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return name, nil
		}
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return name, nil
		}
		target, err := root.Readlink(name)
		if err != nil {
			return "", err
		}
		next := path.Join(path.Dir(name), filepath.ToSlash(target))
		if filepath.IsAbs(target) || next == ".." || strings.HasPrefix(next, "../") {
			return "", fmt.Errorf("%s is a link that leaves the project: not written", name)
		}
		name = next
	}
	return "", fmt.Errorf("%s: too many links", name)
}

func (c change) write(root *os.Root) error {
	if err := root.MkdirAll(path.Dir(c.name), 0o755); err != nil {
		return err
	}
	// A file that exists is replaced whole, so a failure halfway loses nothing.
	name := c.name
	if !c.mustBeNew {
		name += ".stormo-tmp"
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, c.mode)
	if err != nil {
		return err
	}
	_, err = f.Write(c.new)
	err = errors.Join(err, f.Chmod(c.mode), f.Close())
	if err == nil && name != c.name {
		err = root.Rename(name, c.name)
	}
	if err != nil {
		_ = root.Remove(name)
	}
	return err
}

// jobList names the jobs of the project. Only valid names reach the text: it is
// read as instructions.
func jobList(dir string) string {
	if p, _, err := config.Load(dir); err == nil {
		var names []string
		for _, name := range slices.Sorted(maps.Keys(p.Jobs)) {
			if config.ValidName(name) {
				names = append(names, "`"+name+"`")
			}
		}
		if len(names) > 0 {
			return "Jobs: " + strings.Join(names, ", ") + "."
		}
	}
	return "`stormo jobs` lists the jobs."
}

// style is how the lines of a file end, and whether the last one does.
func style(b []byte) (eol string, final bool) {
	eol = "\n"
	if bytes.Contains(b, []byte("\r\n")) {
		eol = "\r\n"
	}
	return eol, bytes.HasSuffix(b, []byte("\n"))
}

// merge puts block between the markers of old, or after it, and leaves every
// other byte as it is.
func merge(old []byte, block string) ([]byte, error) {
	eol, final := style(old)
	block = strings.ReplaceAll(block, "\n", eol)
	var begin, end []int // where the marker lines start and end
	at := 0
	for _, line := range strings.SplitAfter(string(old), "\n") {
		text := strings.TrimRight(line, "\r\n")
		switch text {
		case markBegin:
			begin = append(begin, at)
		case markEnd:
			end = append(end, at+len(text))
		}
		at += len(line)
	}
	switch {
	case len(begin) == 0 && len(end) == 0:
		if len(old) == 0 {
			return []byte(block + eol), nil
		}
		out := string(old)
		if !final {
			return []byte(out + eol + eol + block), nil
		}
		return []byte(out + eol + block + eol), nil
	case len(begin) != 1 || len(end) != 1 || end[0] < begin[0]:
		return nil, fmt.Errorf("needs one %s line followed by one %s line: fix or remove them", markBegin, markEnd)
	}
	return []byte(string(old[:begin[0]]) + block + string(old[end[0]:])), nil
}

// The fields are in the order they are read in.
type hookRun struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type hookEntry struct {
	Matcher string    `json:"matcher"`
	Hooks   []hookRun `json:"hooks"`
}

// addHook adds the hook to the settings of Claude Code. It only inserts text:
// every byte that is there stays.
func addHook(old []byte, exists bool) ([]byte, error) {
	entry := hookEntry{"Bash", []hookRun{{"command", hookCommand}}}
	if !exists {
		b, err := json.MarshalIndent(map[string]any{"hooks": map[string]any{"PreToolUse": []hookEntry{entry}}}, "", "  ")
		return append(b, '\n'), err
	}
	want, err := object(old)
	if err != nil {
		return nil, err
	}
	hooks, ok := want["hooks"].(map[string]any)
	if _, there := want["hooks"]; !there {
		hooks, ok = map[string]any{}, true
		want["hooks"] = hooks
	}
	before, isList := hooks["PreToolUse"].([]any)
	_, there := hooks["PreToolUse"]
	if !ok || there && !isList {
		return nil, errors.New("hooks.PreToolUse is not a list: fix it, then run this again")
	}
	for _, e := range before {
		m, _ := e.(map[string]any)
		list, _ := m["hooks"].([]any)
		for _, h := range list {
			if h, _ := h.(map[string]any); h["command"] == hookCommand {
				return old, nil
			}
		}
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	var added any
	if err := json.Unmarshal(encoded, &added); err != nil {
		return nil, err
	}
	hooks["PreToolUse"] = append(before, added)

	// The innermost of hooks and PreToolUse that is there gets what is missing.
	at, key, value := bytes.IndexByte(old, '{'), "hooks", any(map[string]any{"PreToolUse": []hookEntry{entry}})
	if start, found := member(old, at, "hooks"); found {
		at, key, value = start, "PreToolUse", []hookEntry{entry}
		if start, found := member(old, at, "PreToolUse"); found {
			at, key, value = start, "", entry
		}
	}
	out, err := insert(old, at, key, value)
	if err != nil {
		return nil, err
	}
	if got, err := object(out); err != nil || !reflect.DeepEqual(got, want) {
		return nil, errors.New("cannot add the hook without changing the rest: add it by hand")
	}
	return out, nil
}

// object reads text that is one JSON object and nothing else.
func object(b []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v map[string]any
	if err := d.Decode(&v); err != nil || v == nil {
		return nil, errors.New("is not a JSON object: fix it, then run this again")
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("text follows the JSON object: fix it, then run this again")
	}
	return v, nil
}

// walk reads the object or list of valid JSON that opens at b[at]. It calls
// each with the key and the bounds of every value, and returns where the
// closing bracket is.
func walk(b []byte, at int, each func(key string, start, end int)) int {
	d := json.NewDecoder(bytes.NewReader(b[at:]))
	_, _ = d.Token()
	for d.More() {
		var key json.Token
		if b[at] == '{' {
			key, _ = d.Token()
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			break
		}
		end := at + int(d.InputOffset())
		name, _ := key.(string)
		each(name, end-len(raw), end)
	}
	_, _ = d.Token()
	return at + int(d.InputOffset()) - 1
}

// member is where the value of key starts in the object at b[at]. The last one
// counts, as it does for whoever reads the file.
func member(b []byte, at int, key string) (start int, found bool) {
	walk(b, at, func(k string, s, _ int) {
		if k == key {
			start, found = s, true
		}
	})
	return start, found
}

// insert adds value, with its key in an object, as the last of what opens at
// old[at], laid out as its neighbours are.
func insert(old []byte, at int, key string, value any) ([]byte, error) {
	last := 0
	closing := walk(old, at, func(_ string, _, end int) { last = end })
	empty := last == 0
	if empty {
		last = at + 1
	}
	eol, _ := style(old)
	layout := old[at:closing]
	if empty {
		layout = bytes.TrimSpace(old)
	}
	compact := !bytes.Contains(layout, []byte("\n"))

	indentAt := func(i int) string {
		line := old[bytes.LastIndexByte(old[:i], '\n')+1:]
		return string(line[:len(line)-len(bytes.TrimLeft(line, " \t"))])
	}
	unit := "  "
	if m := indented.FindSubmatch(old); m != nil {
		unit = string(m[1])
	}
	indent := indentAt(last - 1)
	if empty {
		indent = indentAt(at) + unit
	}

	var encoded []byte
	var err error
	if compact {
		encoded, err = json.Marshal(value)
	} else {
		encoded, err = json.MarshalIndent(value, indent, unit)
	}
	if err != nil {
		return nil, err
	}
	text := string(encoded)
	if key != "" {
		colon := ":"
		if !compact {
			colon = ": "
		}
		text = strconv.Quote(key) + colon + text
	}
	if !compact {
		text = eol + indent + strings.ReplaceAll(text, "\n", eol)
		// The closing bracket of what was "{}" needs a line of its own.
		if empty && !bytes.Contains(old[at:closing], []byte("\n")) {
			text += eol + indentAt(at)
		}
	}
	if !empty {
		text = "," + text
	}
	return slices.Concat(old[:last], []byte(text), old[last:]), nil
}

var indented = regexp.MustCompile(`(?m)^([ \t]+)\S`)

// diff shows the lines that change, as one block: what init edits is one.
func diff(old, new []byte) string {
	lines := func(b []byte) []string {
		if len(b) == 0 {
			return nil
		}
		return strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), "\n")
	}
	a, b := lines(old), lines(new)
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	var out strings.Builder
	for _, l := range a {
		out.WriteString("-" + l + "\n")
	}
	for _, l := range b {
		out.WriteString("+" + l + "\n")
	}
	return out.String()
}
