// Package cli implements the stormo command.
package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/sched"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/update"
)

// App is the command with its environment made explicit.
type App struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Home           string
	Cwd            string
	Version        string // empty: from the build information
	WaitLimit      string // STORMO_WAIT_LIMIT: how long to wait for a job, unless a flag says it

	// Of the command being run.
	json      bool
	maxOutput int           // bytes of a result, 0 for no limit, negative if not given
	waitLimit time.Duration // since began, 0 for no limit
	began     time.Time
	hasJSON   bool         // it knows --json
	log       *untilBroken // the log that is followed, if any
	repeats   bool         // it can be repeated, and has no secret in its arguments
	again     string       // itself, empty if it is not one to repeat, or too long

	// Changed by tests only.
	detect    func(context.Context) model.NodeInfo
	dial      func(ctx context.Context, network, address string) (net.Conn, error)
	poll      time.Duration // between two looks at a job, at most; the first pause of a join
	soon      time.Duration // between the first looks
	submitFor time.Duration // how long a lost submission, or a broken upload, is tried again
	outage    time.Duration // how long waiting goes on without a coordinator
	// interactive tells whether Stdin is a terminal.
	interactive func() bool
	quiet       time.Duration // between two signs of life without a terminal
	grace       time.Duration // that a transfer has at least, also after the limit
	tty         bool          // stdout counts as a terminal
}

type command struct {
	usage, about, example string
	run                   func(a *App, ctx context.Context, name string, args []string) int
}

// commands is filled in init: the commands read it for their help.
var commands map[string]command

func init() {
	commands = map[string]command{
		"run": {"run <job>... [--failed] [--fresh] [--node NAME] [--detach | --follow] [--allow-local-services]\n" +
			"           [--wait-limit DURATION] [--max-output BYTES] [--json]",
			"Run a job of stormo.yaml on the current code, uncommitted changes included, and wait for it.\n" +
				"--failed repeats only the tests that failed in the last run from this folder: a success is then partial, not one\n" +
				"of the job. With a junit suite it needs suite.rerun in stormo.yaml. After a job with shards it repeats those of all\n" +
				"its parts in one job.\n" +
				"--detach returns as soon as the job is queued, with exit code 5.\n" +
				"Several jobs run on the same copy of the code and give one result, a success only if each of them is one. They\n" +
				"never run on this machine. --failed, --follow and --allow-local-services take one job.\n" +
				"A job with shards runs in parts, which are several jobs: it is a success only if every part is one and no two ran\n" +
				"the same tests.\n\n" + aboutWait,
			"stormo run test --follow", (*App).run},
		"wait": {"wait <id>... [--wait-limit DURATION] [--max-output BYTES] [--json]",
			"Wait for a job and show its result, or for several that ran on the same code and show one result.\n\n" + aboutWait,
			"stormo wait 12", (*App).wait},
		"attach": {"attach <id> [--wait-limit DURATION] [--max-output BYTES] [--json]",
			"Wait for a job while printing its log.\n\n" + aboutWait, "stormo attach 12", (*App).wait},
		"results": {"results <id>... [--check] [--wait-limit DURATION] [--max-output BYTES] [--json]",
			"Show the result of a job that is over.\n" +
				"--check exits with 0 only if the job succeeded in full and the code and configuration in this folder are still\n" +
				"those it ran with; else with 1, the reason and the command to run, or with 5 if it is not over. It takes several\n" +
				"jobs too, and with one part of a job with shards it wants all the others.\n" +
				"The log and the artifacts are fetched until --wait-limit; the same command goes on with what is missing.\n\n" + aboutOutput,
			"stormo results 12 --check", (*App).results},
		"cancel": {"cancel <id>...",
			"Cancel jobs: those of your access, of the accesses whose name starts with yours and a dot, and any as an admin.",
			"stormo cancel 12 13", (*App).cancel},
		"jobs": {"jobs", "List the jobs of this project.", "stormo jobs", (*App).jobs},
		"init": {"init [--write] [--agent claude|codex|cursor] [--hook]",
			"Propose a stormo.yaml for this project, or with --agent short instructions for an AI agent. --hook adds to\n" +
				"Claude Code a hook that sends test commands to stormo. It shows the change and writes it after a yes on a\n" +
				"terminal, or with --write. An existing stormo.yaml is never overwritten.",
			"stormo init --agent claude --hook", (*App).init},
		"hook": {"hook claude", "Answer the hook that \"stormo init --agent claude --hook\" sets up.",
			"stormo hook claude < event.json", (*App).hook},
		"validate": {"validate", "Check stormo.yaml.", "stormo validate", (*App).validate},
		"status":   {"status [--brief] [--json]", "Show the nodes and the unfinished jobs.", "stormo status --brief", (*App).status},
		"node enroll": {"node enroll <name> [--only NAMES | --common] [--replace] [--out FILE]",
			"Print an access string with which a machine joins as a node, or write it to a private file. It works once and\n" +
				"for 15 minutes. --replace lets it take the place of an existing node, which works until then.\n" +
				"With --only ana,bob the node takes only the jobs of these people, with --common those of everybody. One of the\n" +
				"two is needed once more than one person can send jobs; with --replace the list of the present node stays.",
			"stormo node enroll n1 --out n1.access", (*App).enroll},
		"node drain":  {"node drain <name>", "Give a node no new jobs.", "stormo node drain n1", (*App).node},
		"node resume": {"node resume <name>", "Give a drained node jobs again.", "stormo node resume n1", (*App).node},
		"node remove": {"node remove <name>",
			"Forget a node. Its jobs start again at once elsewhere, while it can go on running them for up to a minute:\n" +
				"\"stormo node drain\" first, and waiting for its jobs to end, avoids that.", "stormo node remove n1", (*App).node},
		"token create": {"token create <name> --role admin|user|viewer [--expires DURATION] [--out FILE] [--data DIR]",
			"Print an access string with which a person or a machine uses the coordinator, or write it to a private file. It is\n" +
				"not shown again. A viewer reads the state, the jobs, their logs and artifacts; a user also runs jobs and cancels\n" +
				"its own, those of ana.agent being ana's too; an admin can do everything. --expires takes a duration such as 90d.\n" +
				"A name is never given twice.\n\n" +
				aboutRecovery,
			"stormo token create ana --role user --expires 90d --out ana.access", (*App).tokenCreate},
		"token list": {"token list [--json]", "List the accesses, with their role, expiry and last use.", "stormo token list", (*App).tokenList},
		"token revoke": {"token revoke <name>",
			"End an access for good, its open requests included, and cancel its unfinished jobs. The last valid admin cannot be\n" +
				"revoked. With an admin go the invitations of \"stormo node enroll\" that nobody has used.\n\n" + aboutRecovery,
			"stormo token revoke ana", (*App).tokenRevoke},
		"audit": {"audit [--since DURATION] [--until TIME] [--json]",
			"Show who did what with jobs, nodes and accesses, and how it ended, in the last 24h or in --since. Only for admins.\n" +
				"It shows 10,000 rows at most, the last ones, and then says the command for those before. --until takes a time, such\n" +
				"as 2026-01-31T12:00:00Z, or how long ago, such as 2d.",
			"stormo audit --since 7d", (*App).audit},
		"connect": {"connect [--replace] <access string | ->",
			"Use a coordinator, given an access string. Ask an administrator for one, made with\n" +
				"\"stormo token create <name> --role user\"; if you run the coordinator, \"stormo server\" says at its start where\n" +
				"yours is. With - the string is read from standard input: prefer that, because other users of this machine can see\n" +
				"the arguments of a command.\n" +
				"The result is config.yaml; there, \"fallback: never\" keeps jobs off this machine while the coordinator is away.",
			"stormo connect - < ana.access", (*App).connect},
		"server": {"server [--listen ADDRESS] [--url HOST:PORT[,HOST:PORT...]] [--data DIR] [--tls-cert FILE --tls-key FILE]\n" +
			"      [--keep-snapshots DURATION] [--keep-files DURATION] [--keep-history DURATION]",
			"Run the coordinator, on this machine only unless --listen says otherwise. --url is the address that others\n" +
				"use to reach it, or more with commas: they are tried in that order. Connections are always encrypted: with a certificate of its own, or with the given one,\n" +
				"which clients then check as a browser does.\n" +
				"Jobs that run on this machine too can read its files: what they print hides the token and the key of the default\n" +
				"--data only, not those of another folder or of --tls-key.\n\n" +
				"Once an hour it deletes what is old: the code of a job --keep-snapshots after it ended (7d), its log and\n" +
				"artifacts after --keep-files (30d), the job itself after --keep-history (180d), rows of the audit log after\n" +
				"a year. After a jump of the clock of more than 7 days, it waits a day before it deletes anything.",
			"stormo server --listen :7711 --url build.example.com:7711", (*App).server},
		"server backup": {"server backup FILE [--data DIR] [--with-files]",
			"Write a copy of the coordinator's database to FILE, mode 600, while \"stormo server\" runs or not; run it on its\n" +
				"machine. The copy holds the jobs, nodes, accesses and audit log, with hashes of the tokens and no token. It does\n" +
				"not hold the code, logs and artifacts of the jobs, the API token, the key and the certificate: without the last\n" +
				"three, clients and nodes must connect again after a restore. --with-files makes FILE a tar archive with all of\n" +
				"these, and then FILE holds the API token and the key: keep it as they are kept. A certificate given with\n" +
				"--tls-cert is never in it. To restore, see docs/operations.md.",
			"stormo server backup stormo-backup.tar --with-files", (*App).serverBackup},
		"agent": {"agent [--join <access string | ->] [--max-jobs N] [--path-extra DIRS] [--min-free-disk GiB] [--max-load N]\n" +
			"      [--min-free-memory PERCENT] [--power ignore|warn|require] [--only NAMES]\n" +
			"      [--keep-folders DURATION]",
			"Run jobs on this machine for a coordinator. The first time, --join takes a string of\n" +
				"\"stormo node enroll\". With - it is read from standard input: prefer that, because other users of this\n" +
				"machine can see the arguments of a command.\n" +
				"The secrets of a project are KEY=value lines in secrets/<project>.env, in ~/.stormo, mode 600. A job gets those\n" +
				"it names in \"secrets\".\n\n" +
				"The node gets no job with less than --min-free-disk free (10), and no heavy one with a load per CPU of\n" +
				"--max-load or more (1.5; 1000 for no limit) or less than --min-free-memory percent of its RAM available (15).\n" +
				"--power says what running on battery does: warn (shown by status and doctor, the default), ignore, or require\n" +
				"(no job until on mains power; the running ones go on).\n" +
				"Folders of projects that no job used for --keep-folders (30d) are emptied, and sooner, one at a time, when the\n" +
				"disk has less than --min-free-disk free. 0 keeps them for ever.\n" +
				"--only ana,bob, with --join, takes only the jobs of these people: for a computer that others must not use. It wins\n" +
				"over the access string; \"stormo agent only\" shows and changes it later. Joining again never opens a computer.",
			"stormo agent --join - < n1.access", (*App).agent},
		"agent only": {"agent only [NAMES | --common]",
			"Show whose jobs this computer takes as a node, or change it: only those of some people, or with --common those of\n" +
				"everybody. ana stands for the accesses ana, ana.agent and so on. It is the line \"only\" of agent/config.yaml, in\n" +
				"~/.stormo; a running agent reads it again within a minute, and the jobs that run go on.\n" +
				"When the list lets in somebody new, within a minute the node stops getting jobs. When \"stormo status\" says\n" +
				"draining, an administrator runs \"stormo node resume\": before that it does nothing.",
			"stormo agent only ana,bob", (*App).agentOnly},
		"service": {"service install server|agent [-- ARGUMENTS] | service restart|uninstall server|agent | service status",
			"Make the coordinator or the agent start by itself, for your user. What follows -- is passed to it.\n" +
				"Its file gets what a job inherits from your login shell (PATH, HOME, LANG, JAVA_HOME, DOCKER_HOST, the\n" +
				"proxies without a password, and the like) and STORMO_HOME.\n" +
				"The agent must have joined before: a service never gets an access string.\n" +
				"restart starts the service again with the file it has, and so with its options: after an update of the\n" +
				"program, say. Like install, it stops the running one first, and an agent ends its jobs: do it when none runs.",
			"stormo service install agent -- --max-jobs 2", (*App).service},
		"doctor": {"doctor [--json]",
			"Check this machine, as a client, as a node or both: one line for each check, with what solves it. Nothing is\n" +
				"changed. The exit code is 4 if a check fails.\n" +
				"The lines hold no token or secret. They do show the address of the coordinator, the names of the access and of the\n" +
				"secrets that are missing, folders below your home and versions of tools: look before you publish them.",
			"stormo doctor", (*App).doctor},
		"update": {"update [VERSION] [--check] [--from FOLDER] [--now] [--wait-limit DURATION]",
			"Replace this program with a release signed by the maintainer, and restart the services that run it. Without VERSION\n" +
				"it takes the latest release on the computer of the coordinator, and elsewhere the version of the coordinator.\n" +
				"--check says what there is and changes nothing. --from takes SHA256SUMS, SHA256SUMS.sig and the program from a\n" +
				"folder instead of GitHub.\n" +
				"The node takes no more jobs and those it has go on to their end, for --wait-limit at most (9m; 0 for no limit):\n" +
				"then the command ends with exit code 5 and nothing is changed. --now stops them, and they start again.\n" +
				"If a service does not work with the new program, the one of before comes back. Run it again after a power cut: it\n" +
				"restarts what still runs another version.",
			"stormo update --check", (*App).update},
		"version": {"version [--json]",
			"Print the version. With --json: also the commit, whether the source was changed, the protocol, the Go\n" +
				"version and the platform.",
			"stormo version", (*App).version},
	}
}

const (
	aboutRecovery = "When no admin access works: on the coordinator's machine, as the user that runs it, --data makes one in its data\n" +
		"directory without asking it, whether \"stormo server\" is running or not:\n" +
		"  stormo token create <new name> --role admin --data ~/.stormo/server"
	aboutOutput = "The result is short: 400 bytes for a success, for each job if there are several, 4096 for a failure.\n" +
		"--max-output changes that, 0 shows everything.\n" +
		"Its last line, next:, is what to do. --json is not cut."
	aboutWait = "If the job is not over after --wait-limit, the command ends with exit code 5 and the job goes on. The default is\n" +
		"$STORMO_WAIT_LIMIT, else 9m; 0 waits without a limit. It does not apply to \"stormo run\" on this machine: there the\n" +
		"job ends with the command.\n\n" +
		aboutOutput
)

const usage = `usage: stormo <command> [arguments]

  run <job>...     run jobs of this project and wait for them
  wait <id>...     wait for jobs
  attach <id>      wait for a job, printing its log
  results <id>     show the result of a job
  cancel <id>...   cancel jobs
  jobs             list the jobs of this project
  init             propose stormo.yaml, or instructions for agents
  validate         check stormo.yaml
  status           show nodes and queue
  node enroll|drain|resume|remove <name>
  token create|list|revoke
                   manage who can use the coordinator
  audit            show who did what
  connect <string> use a coordinator
  server           run the coordinator
  server backup <file>
                   copy its data
  agent            run jobs on this machine
  agent only [names]
                   show or choose whose jobs this machine takes
  service          start the server or the agent by itself, or restart it
  update           replace this program with a signed release
  doctor           check this machine and say what to fix
  version          print the version

exit codes: 0 success, 1 job failed, 2 infrastructure failure, 3 no node, 4 configuration, 5 still running

example:
  stormo run test
  stormo <command> --help
`

// Signals sets up the signals of the process. The context ends when it is asked
// to stop, and a write to a closed stdout or stderr fails instead of killing it.
func Signals(parent context.Context) (context.Context, context.CancelFunc) {
	// Caught, not ignored: the jobs would inherit an ignored signal.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	stop := []os.Signal{os.Interrupt, syscall.SIGTERM}
	// Under nohup the hangup stays ignored.
	if !signal.Ignored(syscall.SIGHUP) {
		stop = append(stop, syscall.SIGHUP)
	}
	// A second signal is ignored too: the agent must end its jobs and return.
	return signal.NotifyContext(parent, stop...)
}

// Run executes a command and returns the process exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	c := *a
	if c.detect == nil {
		c.detect = platform.Detect
	}
	if c.poll == 0 {
		c.poll = time.Second
	}
	if c.soon == 0 {
		c.soon = 50 * time.Millisecond
	}
	if c.submitFor == 0 {
		c.submitFor = 30 * time.Second
	}
	if c.outage == 0 {
		c.outage = 2 * time.Minute
	}
	if c.quiet == 0 {
		c.quiet = time.Minute
	}
	if c.grace == 0 {
		c.grace = 20 * time.Second
	}
	c.tty = c.tty || isTerminal(c.Stdout)
	c.began = time.Now()
	// Known before any parsing: a wrong usage must be told in JSON too.
	c.json = slices.Contains(args, "--json") || slices.Contains(args, "-json")
	if len(args) == 0 {
		return c.wrongUsage("", usage)
	}
	name, rest := args[0], args[1:]
	switch name {
	case "help", "--help", "-h":
		_, _ = fmt.Fprint(c.Stdout, usage)
		return model.ExitOK
	case "server":
		if len(rest) > 0 && rest[0] == "backup" {
			name, rest = "server backup", rest[1:]
		}
	case "agent":
		if len(rest) > 0 && rest[0] == "only" {
			name, rest = "agent only", rest[1:]
		}
	case "node", "token":
		if len(rest) > 0 && commands[name+" "+rest[0]].run != nil {
			name, rest = name+" "+rest[0], rest[1:]
			break
		}
		help := "usage: stormo node enroll|drain|resume|remove <name>\n\nexample:\n  stormo node enroll n1\n"
		if name == "token" {
			help = "usage: stormo token create|list|revoke\n\nexample:\n  stormo token create ana --role user\n"
		}
		if len(rest) == 1 && (rest[0] == "--help" || rest[0] == "-h") {
			_, _ = fmt.Fprint(c.Stdout, help)
			return model.ExitOK
		}
		return c.wrongUsage("", help)
	}
	cmd, ok := commands[name]
	if !ok {
		return c.wrongUsage(fmt.Sprintf("unknown command %q", name), usage)
	}
	// The others are for a person, and some take a secret as an argument.
	switch name {
	case "run", "wait", "attach", "results", "cancel", "jobs", "init", "validate", "status", "token list", "audit":
		c.repeats, c.again = true, shellLine(append([]string{"stormo"}, args...)...)
	}
	c.hasJSON = strings.Contains(cmd.usage, "[--json]")
	return cmd.run(&c, ctx, name, rest)
}

func help(name string) string {
	c := commands[name]
	return fmt.Sprintf("usage: stormo %s\n\n%s\n\nexample:\n  %s\n", c.usage, c.about, c.example)
}

func flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// For parse: one positional argument or more, and one at most.
const (
	some     = -1
	optional = -2
)

// parse reads flags before and after the n positional arguments. When done, the
// command is over with that exit code: help was asked, or the usage is wrong.
func (a *App) parse(fs *flag.FlagSet, args []string, n int) (pos []string, code int, done bool) {
	for {
		err := fs.Parse(args)
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(a.Stdout, help(fs.Name()))
			return nil, model.ExitOK, true
		}
		if err != nil {
			return nil, a.wrongUsage(err.Error(), help(fs.Name())), true
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	wrong := len(pos) != n
	switch n {
	case some:
		wrong = len(pos) == 0
	case optional:
		wrong = len(pos) > 1
	}
	if wrong {
		return nil, a.wrongUsage("", help(fs.Name())), true
	}
	return pos, 0, false
}

// wrongUsage says why, if there is more to say than the usage itself.
func (a *App) wrongUsage(why, usage string) int {
	if why = withoutAccess(why); why != "" {
		a.notice("%s", why)
	} else {
		why = "wrong usage"
	}
	_, _ = fmt.Fprint(a.Stderr, usage)
	next := &api.Next{Kind: api.NextFix, Command: "stormo --help"}
	if a.json {
		a.writeJSON(api.Error{Error: why, ExitCode: model.ExitConfig, Next: next})
	} else {
		_, _ = fmt.Fprintln(a.Stderr, a.nextAfterError(next))
	}
	return model.ExitConfig
}

// maxNotice leaves room for the next step in the 4 KB of a failure.
const maxNotice = 3000

// notice says on stderr what is not the result of the command. A text can hold
// names of files: its lines after the first one are set apart.
// It is cut at maxNotice, as a result is.
func (a *App) notice(format string, args ...any) {
	text := strings.Split(fmt.Sprintf(format, args...), "\n")
	size := 0
	for i, line := range text {
		text[i] = model.OneLine(line, math.MaxInt)
		size += len(text[i])
	}
	if size > maxNotice {
		first := model.OneLine(text[0], maxNotice)
		kept, shown := 1, len(first)
		for kept < len(text) && shown+len(text[kept]) <= maxNotice {
			shown += len(text[kept])
			kept++
		}
		cut := fmt.Sprintf("cut: %s, %s more", model.Count(len(text)-kept, "line"), model.Count(size-shown, "byte"))
		if a.hasJSON {
			cut += ", whole with --json"
		}
		text = append(append([]string{first}, text[1:kept]...), cut)
	}
	fmt.Fprintf(a.Stderr, "stormo: %s\n", strings.Join(text, "\n  "))
}

func (a *App) writeJSON(v any) {
	_ = json.NewEncoder(a.Stdout).Encode(v) // nobody to tell
}

// fail ends a command that has no result. With --json the refusal is the value.
func (a *App) fail(code int, err error) int {
	if code == model.ExitOK {
		code = model.ExitInfra // a failure never reads as success
	}
	return a.failNext(code, err, a.nextAfter(code))
}

// mistake is fail for something wrong in the project, which whoever works on it
// can mend: no person has to be asked.
func (a *App) mistake(err error) int {
	return a.failNext(model.ExitConfig, err, &api.Next{Kind: api.NextFix, Command: a.again})
}

type project struct {
	root string
	*config.Project
	services *config.Services
}

// project loads and checks the stormo.yaml of the current directory.
func (a *App) project() (project, bool) {
	var p project
	var err error
	if p.root, err = config.FindRoot(a.Cwd); err == nil {
		p.Project, p.services, err = config.Load(p.root)
	}
	if err != nil {
		a.mistake(err)
		return p, false
	}
	if errs := config.Validate(p.Project, p.services, p.root); len(errs) > 0 {
		a.mistake(errors.Join(errs...))
		return p, false
	}
	return p, true
}

func (a *App) validate(_ context.Context, name string, args []string) int {
	if _, code, done := a.parse(flags(name), args, 0); done {
		return code
	}
	p, ok := a.project()
	if !ok {
		return model.ExitConfig
	}
	m, _, err := p.snapshot(a.Home, a.notice)
	if err != nil {
		return a.notCopied(p.root, err)
	}
	var errs []error
	for _, pattern := range p.SetupInputs {
		match := snapshot.Pattern(pattern)
		if !slices.ContainsFunc(m.Entries, func(e snapshot.Entry) bool { return match(e.Path) }) {
			errs = append(errs, fmt.Errorf("%s: setup.inputs: %q matches no file of the copy: fix it or remove it", config.ProjectFile, pattern))
		}
	}
	for _, job := range slices.Sorted(maps.Keys(p.Jobs)) {
		if err := uncopied(p.root, p.Jobs[job].Suite, m); err != nil {
			errs = append(errs, fmt.Errorf("job %s: %w", job, err))
		}
	}
	if len(errs) > 0 {
		return a.mistake(errors.Join(errs...))
	}
	return model.ExitOK
}

func (a *App) jobs(_ context.Context, name string, args []string) int {
	if _, code, done := a.parse(flags(name), args, 0); done {
		return code
	}
	p, ok := a.project()
	if !ok {
		return model.ExitConfig
	}
	for _, job := range slices.Sorted(maps.Keys(p.Jobs)) {
		// The file is that of a project which may be only just cloned.
		fmt.Fprintf(a.Stdout, "%-20s %s\n", job, plain(describe(p.Jobs[job])))
	}
	return model.ExitOK
}

func describe(j config.Job) string {
	parts := []string{j.Weight}
	if j.Suite != nil {
		parts = append(parts, "suite")
	}
	if j.Shards != nil {
		parts = append(parts, model.Count(*j.Shards, "part"))
	}
	if len(j.Needs.OS) > 0 {
		parts = append(parts, "os: "+strings.Join(j.Needs.OS, "/"))
	}
	for _, tool := range slices.Sorted(maps.Keys(j.Needs.Tools)) {
		parts = append(parts, tool+" "+j.Needs.Tools[tool])
	}
	if len(j.Needs.Services) > 0 {
		parts = append(parts, "services: "+strings.Join(j.Needs.Services, ", "))
	}
	if len(j.Needs.Devices) > 0 {
		parts = append(parts, "devices: "+strings.Join(j.Needs.Devices, ", "))
	}
	if j.Needs.Location != "" {
		parts = append(parts, "only "+j.Needs.Location)
	}
	return strings.Join(parts, " · ")
}

func (a *App) status(ctx context.Context, name string, args []string) int {
	fs := flags(name)
	brief := fs.Bool("brief", false, "")
	fs.BoolVar(&a.json, "json", a.json, "")
	if _, code, done := a.parse(fs, args, 0); done {
		return code
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	limit := callLimit
	if *brief {
		limit = briefLimit // it runs at the start of agent sessions
	}
	var st api.Status
	if err := c.call(ctx, limit, "GET", "/v1/status", nil, &st); err != nil {
		var silent *noAnswer
		if *brief && !a.json && errors.As(err, &silent) {
			_, _ = fmt.Fprintln(a.Stdout, "Stormo unreachable")
			return model.ExitOK
		}
		return a.fail(exitCode(err), err)
	}
	scrub(&st)
	switch {
	case a.json:
		a.writeJSON(st)
	case *brief:
		// Only the nodes that take the jobs of who asks: the others are of no use
		// to this one. An earlier coordinator tells no list, so all of them count.
		if who := st.Access; who != nil {
			st.Nodes = slices.DeleteFunc(st.Nodes, func(n model.Node) bool { return n.Info.Limits.Refuses(who.Name) != "" })
		}
		_, _ = fmt.Fprintln(a.Stdout, briefLine(st))
	default:
		_, _ = fmt.Fprintln(a.Stdout, briefLine(st))
		// The one the others are compared with is not the fastest if one takes less.
		beaten := slices.ContainsFunc(st.Nodes, func(n model.Node) bool {
			return n.Speed != nil && n.Speed.Times > 0 && n.Speed.Times < 1
		})
		for _, n := range st.Nodes {
			tools := []string{}
			for _, tool := range slices.Sorted(maps.Keys(n.Info.Tools)) {
				tools = append(tools, tool+" "+n.Info.Tools[tool])
			}
			state := nodeState(n) + since(n)
			if n.Info.CPUs > 0 { // a node never seen has not told them
				state += ", " + model.Count(n.Info.CPUs, "processor")
			}
			fmt.Fprintf(a.Stdout, "%s: %s, %d heavy, %d light, %s\n", n.ID, state, n.Heavy, n.Light, strings.Join(tools, ", "))
			used := slices.DeleteFunc(slices.Clone(n.Info.Limits.Only), func(name string) bool { return slices.Contains(n.NoAccess, name) })
			if len(used) > 0 {
				fmt.Fprintf(a.Stdout, "  only for %s\n", strings.Join(used, ", "))
			}
			for _, name := range n.NoAccess {
				fmt.Fprintf(a.Stdout, "  only for %s (no valid access has this name)\n", name)
			}
			// A node never seen has told nothing, and an earlier coordinator has no version.
			if v := n.Info.Version; st.Version != "" && v != st.Version && !n.LastSeen.IsZero() {
				fmt.Fprintf(a.Stdout, "  runs %s, the coordinator %s%s\n", cmp.Or(v, "an earlier version"), st.Version,
					updateAdvice(v, st.Version))
			}
			for _, issue := range n.Info.PowerIssues {
				fmt.Fprintf(a.Stdout, "  power: %s\n", issue)
			}
			if line := speedLine(n.Speed, beaten); line != "" {
				fmt.Fprintf(a.Stdout, "  speed: %s\n", line)
			}
		}
		// Whose each job is matters only if some are of another access.
		others := st.Access != nil && slices.ContainsFunc(st.Jobs, func(j api.ActiveJob) bool { return j.Submitter != st.Access.Name })
		for _, j := range st.Jobs {
			by := ""
			if others && j.Submitter != "" {
				by = ", by " + j.Submitter
			}
			at := ""
			if j.NodeID != "" {
				at = " on " + j.NodeID
			}
			why := because(model.Job{State: j.State, Wait: j.Wait, WaitReason: j.WaitReason})
			if why != "" {
				why = fmt.Sprintf(", waiting, %s%s", j.Wait, why)
			}
			fmt.Fprintf(a.Stdout, "job %s: %s of %s%s, %s%s%s\n", j.ID, j.Name, j.Project, by, j.State, at, why)
		}
		if n := st.Queued + st.Running - len(st.Jobs); n > 0 && len(st.Jobs) > 0 {
			fmt.Fprintf(a.Stdout, "and %s\n", model.Count(n, "more unfinished job"))
		}
	}
	return model.ExitOK
}

// updateAdvice says where "stormo update" would bring a node and its coordinator
// to the same release, or "" if it would not or the command is not there.
func updateAdvice(node, coordinator string) string {
	if !update.IsRelease(node) || !update.IsRelease(coordinator) {
		return ""
	}
	switch order := update.Compare(node, coordinator); {
	case order < 0 && canUpdate(node):
		return ": stormo update there"
	case order > 0 && canUpdate(coordinator):
		return ": stormo update on the computer of the coordinator"
	}
	return ""
}

// speedLine says how fast a node is, or "" if there is nothing to say: no runs,
// or enough of its own and no other node with enough to compare with.
func speedLine(s *model.NodeSpeed, beaten bool) string {
	switch {
	case s == nil:
	case s.Times > 0 && s.Than == "" && beaten:
		return fmt.Sprintf("the others are compared with it (%s)", model.Count(s.Runs, "run"))
	case s.Times > 0 && s.Than == "":
		return fmt.Sprintf("the fastest (%s)", model.Count(s.Runs, "run"))
	case s.Times > 0:
		return fmt.Sprintf("about %.1f times as long as %s for the same jobs (%s)", s.Times, model.OneLine(s.Than, 100), model.Count(s.Runs, "run"))
	case s.Runs < sched.TrustedRuns:
		return fmt.Sprintf("too few recent runs to tell (%d of %d)", s.Runs, sched.TrustedRuns)
	}
	return ""
}

func nodeState(n model.Node) string {
	switch {
	case !n.Online && n.LastSeen.IsZero():
		return "never connected"
	case !n.Online:
		return "offline for " + model.Age(time.Since(n.LastSeen))
	case n.Drained:
		return "draining"
	}
	return "online"
}

// since is when an offline node was last heard, or "".
func since(n model.Node) string {
	if n.Online || n.LastSeen.IsZero() {
		return ""
	}
	return " (since " + n.LastSeen.Local().Format("2006-01-02 15:04") + ")"
}

func briefLine(st api.Status) string {
	ready := 0
	var warnings []string
	for _, n := range st.Nodes {
		if state := nodeState(n); state == "online" {
			ready++
		} else {
			warnings = append(warnings, n.ID+" "+state)
		}
	}
	line := fmt.Sprintf("Stormo: %s ready, %d running, %d queued", model.Count(ready, "node"), st.Running, st.Queued)
	if len(warnings) > 0 {
		line += " · warning: " + strings.Join(warnings, ", ")
	}
	return line
}
