package cli

import (
	"bytes"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
)

// How much of a log a result reads, and shows: with one job and with several.
const (
	logRead = 64 << 10

	endLines, endBytes   = 20, 2000
	eachLines, eachBytes = 5, 600
	hintLines            = 3 // beside the line that gave the hint
)

// Hints are words of Stormo alone: nothing of the log goes into them.
const (
	hintHeap = "Node.js reached the limit of its own heap, not that of the computer: raise it in the env of the job, " +
		"such as NODE_OPTIONS: --max-old-space-size=8192, or run fewer workers"
	hintGit = "git found no repository: a node with Stormo before 0.3 gets the files without .git; " +
		"stormo status shows the version of each node, docs/copy.md what works"
	// The name of the command is data of the code under test: whether to install it
	// is for who reads to judge.
	hintCommand = "a command is not on the node, its name is in the log below: if this project uses it, install it in " +
		`the setup, or have it installed on a node and ask for it with needs.tools, such as { psql: "*" }`
	hintNoTest = "this part ran no test: if there are fewer test files than parts, lower shards"
	hintStart  = "some tests could not start a program, its name is in their message: it is not on the node, " +
		`or the folder to start it in does not exist; if this project uses the program, needs.tools can ask for it, ` +
		`such as { psql: "*" }`
)

var (
	// V8 writes it only when it dies of it, whatever the code. pnpm -r puts the
	// name of the package before.
	heapLine = regexp.MustCompile(`^(?:.*: )?FATAL ERROR: .*JavaScript heap out of memory$`)
	// How sh, dash, bash, zsh and env say that there is no such command.
	notFound = regexp.MustCompile(`^(?:(?:/bin/)?(?:sh|dash|bash): (?:line )?(?:\d+: )?[^:]+: (?:command )?not found` +
		`|\S+: line \d+: [^:]+: command not found|\S+: \d+: [^:]+: not found` +
		`|zsh(?::\d+)?: command not found: \S+|env: .+: No such file or directory)$`)
	startFailure = regexp.MustCompile(`^(?:Error: )?spawn \S+ ENOENT|exec: "[^"]+": executable file not found in \$PATH`)

	escapes = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[()][A-Za-z0-9]|.)?")
	v8Frame = regexp.MustCompile(`^(?:[^:]+: )?\s*\d+: 0x[0-9a-f]+ `)
)

// why is what tells the cause of a job that ended without success: a hint, and
// the last lines of the log that was saved, at most lines and size of them. The
// log is data of the code under test, masked on the node.
func why(j model.Job, log string, lines, size int) (hint string, end []string) {
	o := j.Outcome
	switch o.Cause {
	case model.CauseCommand, model.CauseSetup, model.CauseTimeout, model.CauseMemory:
	default:
		return "", nil
	}
	if j.State != model.JobFailed && j.State != model.JobInfraFailed {
		return "", nil
	}
	all := logEnd(log)
	said := []string{o.Reason}
	if o.Tests != nil {
		said = append(said, o.Tests.Problems...)
	}
	code := 0
	for _, s := range said {
		if n, ok := model.ExitCodeIn(s); ok {
			code = n
			break
		}
	}
	at := -1 // the line that gave the hint
	find := func(sentence string, match func(string) bool) {
		if i := slices.IndexFunc(all, match); hint == "" && i >= 0 {
			hint, at = sentence, i
		}
	}
	find(hintHeap, heapLine.MatchString)
	if code == 128 || code == 129 {
		find(hintGit, func(line string) bool {
			return strings.HasPrefix(line, "fatal: not a git repository (or any") ||
				strings.HasPrefix(line, "warning: Not a git repository. Use --no-index")
		})
	}
	if code == 127 {
		find(hintCommand, notFound.MatchString)
	}
	if hint == "" && o.Tests != nil && slices.ContainsFunc(o.Tests.Failures, func(f model.Failure) bool { return startFailure.MatchString(f.Message) }) {
		hint = hintStart
	}
	// A suite with its failures says why by itself.
	if t := o.Tests; t != nil && t.Failed > 0 && !t.Incomplete {
		return hint, nil
	}
	if hint != "" {
		lines = hintLines
	}
	// It is a guess, so the end of the log stays long.
	if _, _, _, ok := partOf(j); ok && hint == "" && o.Cause == model.CauseCommand && (o.Tests == nil || o.Tests.Executed == 0) {
		hint = hintNoTest
	}
	from := max(0, len(all)-lines)
	end = all[from:]
	if at >= 0 && at < from {
		end, from = append([]string{all[at]}, end...), from-1
	}
	at = max(at-from, -1) // now in end
	total := 0
	for _, line := range end {
		total += len(line)
	}
	for total > size && len(end) > 1 {
		drop := 0
		if at == 0 {
			drop = 1
		} else {
			at--
		}
		total -= len(end[drop])
		end = slices.Delete(slices.Clone(end), drop, drop+1)
	}
	return hint, end
}

// logEnd is the last lines of the log at path, without what a terminal would not
// show, what Stormo wrote and the native stack of V8. It reads the last logRead
// bytes at most, as a log can be very long.
func logEnd(path string) []string {
	f, err := nowait.Open(path) // a job on this computer can replace it
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	// One byte more, to tell whether the first line is whole.
	from := max(0, info.Size()-logRead-1)
	b, err := io.ReadAll(io.NewSectionReader(f, from, logRead+1))
	if err != nil {
		return nil
	}
	if from > 0 {
		_, b, _ = bytes.Cut(b, []byte("\n"))
	}
	var out []string
	for line := range strings.Lines(string(b)) {
		line = strings.TrimRight(escapes.ReplaceAllString(line, ""), "\r\n")
		line = line[strings.LastIndexByte(line, '\r')+1:] // what a terminal is left with
		if strings.HasPrefix(line, "[stormo] ") || v8Frame.MatchString(line) {
			continue
		}
		line = model.OneLine(line, model.MaxMessage)
		if strings.TrimSpace(line) != "" && (len(out) == 0 || out[len(out)-1] != line) {
			out = append(out, line)
		}
	}
	return out
}
