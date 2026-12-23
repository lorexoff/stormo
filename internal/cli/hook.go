package cli

import (
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strings"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// direct in front of a command lets it pass the hook.
const direct = "STORMO_DIRECT=1"

// testCommand matches the start of a command that runs tests. The first group
// is what stands before the command: assignments, "time", "env", "timeout".
var testCommand = regexp.MustCompile(`^((?:\{\s+|\w+=\S*\s+|(?:time|env)\s+(?:-\S+\s+)*|timeout\s+(?:-[sk]\s+\S+\s+|-\S+\s+)*\d\S*\s+)*)(` +
	`npm (t|(run )?test(:\S+)?)|(yarn|bun)( run)? test(:\S+)?|` +
	`pnpm(\s+(-r|--recursive|-w|--workspace-root|--silent|--if-present|--no-bail|--\S+=\S+|(--filter|-F|-C|--dir)(\s+|=)\S+))*\s+(t|(run\s+)?test(:\S+)?)|` +
	`((npx|bunx|pnpm exec|yarn) )?([^\s=]*/)?(vitest|jest)|` +
	`go(\s+-C(\s+|=)\S+)?\s+(test|tool gotestsum)|cargo (test|nextest)|flutter test|dotnet test|` +
	`make(\s+(-C\s*\S+|-j\d*|-[skBi]|--\S+=\S+|\w+=\S*))*\s+test|` +
	`((uv|poetry) run |([^\s=]*/)?python[\d.]* -m )?([^\s=]*/)?(pytest|unittest)|` +
	`((\./)?gradlew|gradle|(\./)?mvnw|mvn)( -\S+)* test|` +
	`composer test|([^\s=]*/)?(phpunit|pest)|(bundle exec )?(rspec|rake test|rails test)` +
	`)(\s|$)`)

// directLine is a command that starts with the way out: all of it passes.
var directLine = regexp.MustCompile(`^\s*(\w+=\S*\s+)*` + direct + `\s`)

// commandsOf splits a shell line where a new command starts, outside quotes.
// It stops at a here-document, whose lines are text. The hook is a help, not a
// wall: in doubt it lets pass.
// limit: no subshells; a shell parser if that ever matters.
func commandsOf(line string) []string {
	var out []string
	var quote rune
	start := 0
	for i, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case strings.HasPrefix(line[i:], "<<"):
			return append(out, line[start:i])
		case r == '\'' || r == '"':
			quote = r
		case strings.ContainsRune(";&|\n(", r):
			out = append(out, line[start:i])
			start = i + 1
		}
	}
	return append(out, line[start:])
}

// hook answers the PreToolUse hook of Claude Code: exit code 2 stops the
// command and gives the agent what is on stderr. Anything it cannot read passes.
func (a *App) hook(_ context.Context, name string, args []string) int {
	pos, code, done := a.parse(flags(name), args, 1)
	if done {
		return code
	}
	if pos[0] != "claude" {
		return a.wrongUsage("", help(name))
	}
	var in struct {
		Cwd       string `json:"cwd"`
		ToolInput struct {
			Command string `json:"command"`
		} `json:"tool_input"`
	}
	if err := json.NewDecoder(io.LimitReader(a.Stdin, 1<<20)).Decode(&in); err != nil {
		return model.ExitOK
	}
	if in.Cwd == "" {
		in.Cwd = a.Cwd
	}
	if _, err := config.FindRoot(in.Cwd); err != nil {
		return model.ExitOK
	}
	if directLine.MatchString(in.ToolInput.Command) {
		return model.ExitOK
	}
	for _, c := range commandsOf(in.ToolInput.Command) {
		if m := testCommand.FindStringSubmatch(strings.TrimSpace(c)); m != nil && !strings.Contains(m[1], direct+" ") {
			a.notice("run tests with stormo: stormo run <job> (stormo jobs lists them); for one single test, " +
				"or if stormo cannot run (exit 2 or 3), start the command with " + direct)
			return 2
		}
	}
	return model.ExitOK
}
