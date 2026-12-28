package cli

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/agent"
	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/sched"
	"github.com/lorexoff/stormo/internal/tlsid"
	"github.com/lorexoff/stormo/internal/update"
	"github.com/lorexoff/stormo/internal/workspace"
)

// doctorLimit is what each check has. Changed by tests only.
var doctorLimit = 5 * time.Second

const (
	checkOK   = "ok"
	checkWarn = "warn"
	checkFail = "fail"

	maxClockSkew = time.Minute
	expiryNotice = 7 * 24 * time.Hour
	reconnect    = "stormo connect --replace -"
	rejoin       = "stormo agent --join -"
)

// finding is one check. The id stays the same from a version to the next; a
// check that could not be made is left out.
type finding struct {
	ID     string `json:"id"`
	Status string `json:"status"` // ok, warn or fail
	Detail string `json:"detail"` // what was seen
	Fix    string `json:"fix,omitempty"`
}

type diagnosis struct {
	Checks   []finding `json:"checks"`
	ExitCode int       `json:"exit_code"`

	secrets []string `json:"-"` // tokens that no line may hold
}

var userinfo = regexp.MustCompile(`://[^/\s"]*@`)

// withoutHome writes the home folder, which has the name of the user in it, as a
// shell does. Within quotes a shell would not: they start after it.
func withoutHome(s string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return s
	}
	homes := []string{home}
	if real, err := filepath.EvalSymlinks(home); err == nil && real != home {
		homes = append(homes, real)
	}
	for _, home := range homes {
		if len(home) < 2 {
			continue
		}
		s = strings.ReplaceAll(s, "'"+home+"/", "~/'")
		// \B: no letter before the slash, or it is in the middle of another path.
		s = regexp.MustCompile(`\B`+regexp.QuoteMeta(home)+`(/|[\s'",;:)]|$)`).ReplaceAllString(s, "~$1")
	}
	return s
}

// add records a check. The lines are pasted in public: whatever they quote, they
// hold no token, access string or password, nor the home folder.
func (d *diagnosis) add(id, status, detail, fix string) {
	clean := func(s string) string {
		// First, so that an escape code cannot break a secret in two. Not every text
		// is of this machine: some are the coordinator's.
		s = withoutHome(userinfo.ReplaceAllString(withoutAccess(plain(s)), "://...@"))
		for _, secret := range d.secrets {
			if len(secret) >= 4 {
				s = strings.ReplaceAll(s, secret, "...")
			}
		}
		return cutText(strings.Join(strings.Fields(s), " "), 600)
	}
	d.Checks = append(d.Checks, finding{ID: id, Status: status, Detail: clean(detail), Fix: clean(fix)})
}

func (d *diagnosis) ok(id, detail string)        { d.add(id, checkOK, detail, "") }
func (d *diagnosis) warn(id, detail, fix string) { d.add(id, checkWarn, detail, fix) }
func (d *diagnosis) fail(id, detail, fix string) { d.add(id, checkFail, detail, fix) }

// doctor looks at this machine and changes nothing on it.
func (a *App) doctor(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	fl.Bool("json", false, "")
	if _, code, done := a.parse(fl, args, 0); done {
		return code
	}
	d := &diagnosis{Checks: []finding{}}
	_, err := os.Lstat(a.agentConfigPath())
	node := err == nil
	// A machine that is neither is told how to become a client.
	_, err = os.Lstat(a.configPath())
	switch _, coordinator := a.coordinatorAccess(); {
	case err == nil || !node && !coordinator:
		a.checkClient(ctx, d)
	case !node:
		d.ok("client.config", "not there: this machine runs the coordinator only; to use it from here too: "+a.howToConnect())
	}
	a.checkProject(ctx, d)
	if node {
		a.checkNode(ctx, d)
	}

	for _, f := range d.Checks {
		if f.Status == checkFail {
			d.ExitCode = model.ExitConfig
		}
	}
	if a.json {
		a.writeJSON(d)
		return d.ExitCode
	}
	for _, f := range d.Checks {
		line := fmt.Sprintf("%-4s %s: %s", f.Status, f.ID, f.Detail)
		if f.Fix != "" {
			line += " -> " + f.Fix
		}
		_, _ = fmt.Fprintln(a.Stdout, line)
	}
	return d.ExitCode
}

// word is s as one word of a shell: the commands are run as they are written.
func word(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// badConfig is the check of a configuration file that cannot be used.
func (d *diagnosis) badConfig(id, path string, err error, missing, replace string) {
	info, statErr := os.Stat(path)
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
		d.fail(id, path+" is not there", missing)
	case statErr == nil && info.Mode().Perm()&0o077 != 0:
		d.fail(id, fmt.Sprintf("other users can access the token in %s (mode %04o)", path, info.Mode().Perm()), "chmod 600 "+word(path))
	default:
		d.fail(id, err.Error(), "correct "+path+", or write it again with: "+replace)
	}
}

func (a *App) checkClient(ctx context.Context, d *diagnosis) {
	cfg, err := a.loadConfig()
	if err != nil {
		d.badConfig("client.config", a.configPath(), err, a.howToConnect(), reconnect)
		return
	}
	d.secrets = append(d.secrets, cfg.Token)
	d.ok("client.config", a.configPath())
	a.checkConnection(ctx, d, "client", cfg, "/v1/status")
}

// checkConnection sends one request that changes nothing and reads from the
// answer all that concerns the way to the coordinator. The route tells whether
// the token is accepted.
func (a *App) checkConnection(ctx context.Context, d *diagnosis, side string, cfg userConfig, route string) {
	id := func(check string) string { return side + "." + check }
	again := reconnect
	if side == "node" {
		again = rejoin
	}
	const elsewhere = "on the coordinator's machine, look with: stormo service status"
	c, err := a.newClient(cfg, "")
	if err != nil {
		d.fail(id("coordinator"), err.Error(), again)
		return
	}
	if side == "node" {
		c.useBook(a.nodeAddresses(agentConfig{Coordinator: cfg.Coordinator, Fingerprint: cfg.Fingerprint}))
	}
	ctx, cancel := context.WithTimeout(ctx, doctorLimit)
	defer cancel()
	// With other addresses, which one answered is worth saying.
	var at string
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
		at = i.Conn.RemoteAddr().String()
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Coordinator+route, nil) //nolint:gosec // G704: the user's coordinator
	if err != nil {
		d.fail(id("coordinator"), "the URL cannot be used", again)
		return
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set(api.HeaderProtocol, strconv.Itoa(api.Protocol))
	res, err := c.http.Do(req) //nolint:gosec // G704: the user's coordinator
	var untrusted *tls.CertificateVerificationError
	switch {
	case errors.Is(err, tlsid.ErrFingerprint) || errors.As(err, &untrusted):
		d.fail(id("fingerprint"), cfg.Coordinator+": "+err.Error(), "ask an administrator for a new access string, then: "+again)
		return
	case err != nil:
		d.fail(id("coordinator"), cfg.Coordinator+" does not answer: "+withoutURL(err).Error(), elsewhere)
		return
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	protocol := res.Header.Get(api.HeaderProtocol)
	if protocol == "" {
		d.fail(id("coordinator"), fmt.Sprintf("%s is not a Stormo coordinator (status %d)", cfg.Coordinator, res.StatusCode), again)
		return
	}
	answers, host := cfg.Coordinator+" answers", strings.TrimPrefix(cfg.Coordinator, "https://")
	if at != host && slices.ContainsFunc(c.book.list(), func(other string) bool { return other != host }) {
		answers += ", at " + at
	}
	d.ok(id("coordinator"), answers)
	if cfg.Fingerprint == "" {
		d.ok(id("fingerprint"), "none: the system trusts the certificate")
	} else {
		d.ok(id("fingerprint"), "the certificate is the expected one")
	}
	if date, err := http.ParseTime(res.Header.Get("Date")); err == nil {
		// The header has no fractions of a second.
		if skew := time.Since(date).Round(time.Second); skew.Abs() > maxClockSkew {
			d.warn(id("clock"), fmt.Sprintf("this clock and the coordinator's differ by %s", skew.Abs()),
				"set both clocks automatically (on Linux: timedatectl set-ntp true; on macOS: System Settings, Date & Time), then: stormo doctor")
		} else {
			d.ok(id("clock"), "agrees with the coordinator's")
		}
	}
	if protocol != strconv.Itoa(api.Protocol) {
		d.fail(id("protocol"), fmt.Sprintf("coordinator %s, this machine %d", protocol, api.Protocol),
			"update Stormo on the older of the two machines, and compare with: stormo version")
		return // its answer says nothing about the token
	}
	d.ok(id("protocol"), "version "+protocol)

	accepted, refused := id("access"), "the coordinator refuses the token"
	fix := askForAccess + reconnect
	var no api.Error
	if side == "client" && json.Unmarshal(body, &no) == nil && no.Error != "" {
		refused += ": " + no.Error // expired, revoked or unknown
	}
	if side == "node" {
		accepted, fix = id("registration"), "on a client: stormo node enroll <name> --replace; then here: "
		if a.stopService() != "" {
			fix += "stormo service uninstall agent, and " + rejoin +
				"; once it has joined, stop it and, with the arguments of before: stormo service install agent"
		} else {
			fix += rejoin
		}
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		d.fail(accepted, refused, fix)
	// A node has no route that only reads and answers 200: the one asked for
	// does not exist.
	case res.StatusCode == http.StatusOK || side == "node" && res.StatusCode == http.StatusNotFound:
		d.ok(accepted, "the token is accepted")
		var st api.Status
		told := json.Unmarshal(body, &st) == nil
		if told && st.Access != nil { // an older coordinator does not tell
			checkAccess(d, *st.Access)
		}
		// A node is told in the header only, a client of 0.2.0 in the status too.
		theirs := model.OneLine(cmp.Or(res.Header.Get(api.HeaderVersion), st.Version), 64)
		own, who := a.release(), "this program is"
		if side == "node" {
			// The agent that runs can be older than the program that replaced it.
			if s, err := live.ReadAgent(a.Home); err == nil && s.Alive() && s.Version != "" {
				own, who = s.Version, "the agent runs"
			}
		}
		d.checkVersion(id("version"), who, own, theirs)
	default:
		d.warn(accepted, fmt.Sprintf("the coordinator answers with status %d", res.StatusCode), elsewhere)
	}
}

// firstUpdate is the first release that has "stormo update".
const firstUpdate = "v0.3.0"

// canUpdate says whether the release version has "stormo update".
func canUpdate(version string) bool { return update.Compare(version, firstUpdate) >= 0 }

// checkVersion compares a version of this machine with the coordinator's. Only
// two releases have an order: of other builds nothing is to be said.
func (d *diagnosis) checkVersion(id, who, own, theirs string) {
	const byHand = "as docs/install.md says"
	both := who + " " + own + ", the coordinator " + theirs
	switch {
	case theirs == "":
		d.ok(id, who+" "+own+"; the coordinator does not say its version, as one before "+firstUpdate+" does not")
	case own == theirs:
		d.ok(id, who+" "+own+", as the coordinator")
	case !update.IsRelease(own) || !update.IsRelease(theirs):
		d.ok(id, both+": not compared, as they are not both releases")
	case update.Compare(own, theirs) < 0:
		fix := "stormo update"
		if !canUpdate(own) {
			fix = "update Stormo here, " + byHand
		}
		d.warn(id, both, fix)
	default:
		fix := "on the computer of the coordinator: stormo update"
		if !canUpdate(theirs) {
			fix = "update Stormo on the computer of the coordinator, " + byHand
		}
		d.warn(id, both, fix)
	}
}

// checkHold tells why a node that is held takes no jobs. "stormo update" holds it
// while it has the lock on the folder of the program; anybody else should not.
func (a *App) checkHold(d *diagnosis) {
	if _, held := live.Held(a.Home); !held {
		return
	}
	var program string
	if m, err := a.serviceManager(); err == nil && m.Installed("agent") {
		program = m.Runs("agent")
	}
	if program == "" {
		program, _ = serviceExecutable()
	}
	if updating(program) {
		d.ok("node.hold", "\"stormo update\" runs: the node takes no jobs until it ends")
		return
	}
	path := filepath.Join(a.Home, "agent", "hold")
	d.warn("node.hold", "the node takes no jobs: a process keeps "+path+" locked, and no update of this program runs",
		"find it with: lsof "+word(path)+"; then end it")
}

// updating says whether an update of the program has its folder locked.
func updating(program string) bool {
	file, err := filepath.EvalSymlinks(program)
	if err != nil {
		return false
	}
	f, err := os.Open(filepath.Dir(file))
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK) //nolint:gosec // G115: a descriptor fits
}

// checkAccess tells what the access of this client is good for, and until when.
func checkAccess(d *diagnosis, a api.OwnAccess) {
	may := map[model.Role]string{
		model.RoleViewer: "it can read, and cannot run jobs",
		model.RoleUser:   "it can run jobs and cancel its own",
		model.RoleAdmin:  "it can do everything",
	}[a.Role]
	d.ok("client.role", fmt.Sprintf("access %s has the role %s: %s", a.Name, a.Role, may))
	switch at := a.Expires.Local().Format("2006-01-02 15:04"); {
	case a.Expires.IsZero():
		d.ok("client.expiry", "the access does not expire")
	case time.Until(a.Expires) < expiryNotice:
		d.warn("client.expiry", "the access expires on "+at, fmt.Sprintf(
			"ask an administrator for another one, made with: stormo token create <name> --role %s; then: %s", a.Role, reconnect))
	default:
		d.ok("client.expiry", "the access expires on "+at)
	}
}

// command runs a tool that only reads, as a job would run it.
func (a *App) command(ctx context.Context, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, doctorLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: fixed tools and arguments
	cmd.Dir = a.Cwd
	cmd.Env = platform.WithoutGit(platform.JobEnv(os.Environ()))
	cmd.WaitDelay = time.Second
	return cmd.Run()
}

// validProject reads stormo.yaml and says whether it can be used.
func validProject(root string) (*config.Project, bool) {
	p, services, err := config.Load(root)
	return p, err == nil && len(config.Validate(p, services, root)) == 0
}

// checkProject looks at the stormo.yaml of the current directory and at git,
// which makes the copy of it.
func (a *App) checkProject(ctx context.Context, d *diagnosis) {
	root, err := config.FindRoot(a.Cwd)
	if err != nil {
		d.warn("project.file", "no "+config.ProjectFile+" here or above", "in the folder of a project: stormo init --write")
	} else {
		path := filepath.Join(root, config.ProjectFile)
		if _, valid := validProject(root); valid {
			d.ok("project.file", path)
		} else {
			// The errors quote the file, where a secret can be by mistake.
			d.fail("project.file", path+" is not valid; the errors are not repeated here", "read them, and correct it, with: stormo validate")
		}
	}
	switch {
	case a.command(ctx, "git", "--version") != nil:
		d.fail("git", "git does not run", "install git, then: git --version")
	case root != "" && a.command(ctx, "git", "-C", root, "rev-parse", "--is-inside-work-tree") != nil:
		d.fail("git", root+" is not in a git repository, which a job needs to be copied", "git -C "+word(root)+" init")
	default:
		d.ok("git", "available")
	}
}

func (a *App) checkNode(ctx context.Context, d *diagnosis) {
	cfg, err := a.nodeConfig()
	if err != nil {
		d.badConfig("node.config", a.agentConfigPath(), err, rejoin, rejoin+" --only NAMES (without --only for everybody's jobs, once the file is deleted)")
	} else {
		d.secrets = append(d.secrets, cfg.Token)
		d.ok("node.config", a.agentConfigPath())
		a.checkConnection(ctx, d, "node", userConfig{Coordinator: cfg.Coordinator, Fingerprint: cfg.Fingerprint, Token: cfg.Token},
			"/v1/agent/snapshots/"+strings.Repeat("0", 64)) // a snapshot that cannot be there
		a.checkOnly(ctx, d, cfg.Only)
	}
	a.checkService(ctx, d)
	a.checkHold(d)
	a.checkMachine(ctx, d)
	a.checkSecrets(d)
	a.checkFolders(ctx, d)
}

// checkFolders says what the folders of the jobs of this node take.
func (a *App) checkFolders(ctx context.Context, d *diagnosis) {
	ctx, cancel := context.WithTimeout(ctx, doctorLimit)
	defer cancel()
	lanes, all := workspace.Usage(ctx, filepath.Join(a.Home, "agent", "work"))
	if len(lanes) == 0 {
		d.ok("node.folders", "no folders of projects yet")
		return
	}
	var total uint64
	projects := map[string]bool{}
	largest := lanes[0]
	for _, l := range lanes {
		project, _, _ := strings.Cut(l.Folder, "@")
		projects[project] = true
		total += l.Bytes
		if l.Bytes > largest.Bytes {
			largest = l
		}
	}
	about := "about"
	if !all {
		about = "more than"
	}
	d.ok("node.folders", fmt.Sprintf("%d folders of %d projects take %s %.1f GiB, the largest %s with %.1f GiB; "+
		"stormo agent --keep-folders says when unused ones are emptied",
		len(lanes), len(projects), about, float64(total)/(1<<30), largest.Name(), float64(largest.Bytes)/(1<<30)))
}

// checkOnly says whose jobs this node takes. On the computer of the coordinator,
// those of everybody are a danger as soon as somebody else has an access.
func (a *App) checkOnly(ctx context.Context, d *diagnosis, only []string) {
	file, coordinator := a.coordinatorAccess()
	if len(only) > 0 || !coordinator {
		d.ok("node.only", whoseJobs(only))
		return
	}
	others, err := a.otherSenders(ctx)
	if err == nil && len(others) == 0 {
		d.ok("node.only", whoseJobs(only)+"; the coordinator is on it too, and nobody else can send jobs")
		return
	}
	who := "it is not known who has an access"
	if err == nil {
		who = "others with an access: " + strings.Join(others, ", ")
	}
	d.warn("node.only", whoseJobs(only)+", and the coordinator with its data in "+filepath.Dir(file)+
		" is on it too: who can send jobs can become its administrator; "+who, "stormo agent only "+a.sender(ctx))
}

func (a *App) checkService(ctx context.Context, d *diagnosis) {
	if serviceOS != "darwin" && serviceOS != "linux" {
		return
	}
	m, err := a.serviceManager()
	if err != nil {
		return
	}
	const install = "stormo service install agent"
	ctx, cancel := context.WithTimeout(ctx, doctorLimit)
	defer cancel()
	switch {
	case !m.Installed("agent"):
		d.warn("node.service", "not installed: jobs run here only while \"stormo agent\" is open", install)
	case a.ownService(m, "agent") != nil:
		d.warn("node.service", a.ownService(m, "agent").Error(), "stormo service status")
	case !m.Running(ctx, "agent"):
		_, log := a.installedService(m, "agent")
		// Installing replaces the file, with the arguments it holds.
		d.fail("node.service", "installed, not running; its log is "+log,
			"correct what the log says, then install it again, with the arguments that "+m.Path("agent")+" holds after \"--\": "+install)
	case m.OS == "linux" && !m.Lingers(ctx):
		d.warn("node.service", "running, but it stops when you log out", "loginctl enable-linger")
	default:
		d.ok("node.service", "installed and running")
	}
}

// detected asks for the information a node reports, within the limit.
func (a *App) detected(ctx context.Context) (info model.NodeInfo, inTime bool) {
	// What the detection warns about would not be scrubbed: it is shown here.
	old := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	defer slog.SetDefault(old)
	limited, cancel := context.WithTimeout(ctx, doctorLimit)
	defer cancel()
	info = a.detect(limited)
	if limited.Err() == nil {
		return info, true
	}
	// What changes between heartbeats is quick, and was cut with the rest.
	if len(info.OS) > 0 {
		again, cancel := context.WithTimeout(ctx, doctorLimit)
		defer cancel()
		info = platform.Refresh(again, info)
	}
	return info, false
}

func (a *App) checkMachine(ctx context.Context, d *diagnosis) {
	info, inTime := a.detected(ctx)
	var found, unknown []string
	for _, tool := range slices.Sorted(maps.Keys(info.Tools)) {
		if info.Tools[tool] == model.Unknown {
			unknown = append(unknown, tool)
		} else {
			found = append(found, tool+" "+info.Tools[tool])
		}
	}
	seen := "seen from this shell with the environment of a job: " + strings.Join(found, ", ")
	switch {
	case !inTime:
		d.warn("node.tools", fmt.Sprintf("not all tools answered in time (%s); %s", doctorLimit, seen), "when the machine is idle: stormo doctor")
	case len(unknown) > 0:
		d.warn("node.tools", "no version from "+strings.Join(unknown, ", ")+"; "+seen, "run each with --version, then: stormo doctor")
	case len(found) == 0:
		d.warn("node.tools", "no build tool found on the PATH", "install what your jobs need, then: stormo doctor")
	default:
		d.ok("node.tools", seen)
	}

	switch {
	case info.Tools["docker"] == "":
		d.warn("node.docker", "not installed, or does not run: jobs with services cannot run here", "install Docker, then: docker version")
	case !info.DockerRunning:
		d.warn("node.docker", "Docker does not answer: jobs with services cannot run here", "start Docker, then: docker version")
	default:
		d.ok("node.docker", "running")
	}
	if info.Tools["docker"] != "" {
		if a.command(ctx, "docker", "compose", "version") != nil {
			d.warn("node.compose", "docker compose does not run", "install the compose plugin, then: docker compose version")
		} else {
			d.ok("node.compose", "available")
		}
	}

	limits := agent.SavedLimits(filepath.Join(a.Home, "agent", "spool"))
	gib := func(n uint64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }
	switch least := sched.DefaultLimits().For(limits).MinDisk; {
	case info.DiskFree == 0:
		d.warn("node.disk", "the free space could not be read", "stormo doctor")
	case info.DiskFree < least:
		d.fail("node.disk", gib(info.DiskFree)+" free: a node with less than "+gib(least)+" gets no job",
			"free some space, then: stormo doctor")
	default:
		d.ok("node.disk", gib(info.DiskFree)+" free")
	}
	const plugIn = "connect the power adapter, then: stormo doctor"
	switch {
	case info.OnAC:
		d.ok("node.power", "on mains power")
	case limits.Power == model.PowerIgnore:
		d.ok("node.power", "running on battery, which this node ignores")
	case limits.Power == model.PowerRequire:
		d.fail("node.power", "running on battery: with --power require this node gets no job", plugIn)
	default:
		d.warn("node.power", "running on battery", plugIn)
	}
	// Only macOS says how it sleeps.
	if serviceOS == "darwin" {
		checkSleep(d, info.PowerIssues)
	}
}

// checkSleep warns about the one setting that stops a job, which is sleeping on
// mains power. A closed lid is only said: keeping a laptop awake with it closed
// would keep it awake in a bag too.
func checkSleep(d *diagnosis, issues []string) {
	lid := ""
	if slices.ContainsFunc(issues, func(s string) bool { return strings.HasPrefix(s, "closing the lid") }) {
		lid = "; closing the lid puts this node to sleep: keep it open while it works"
	}
	i := slices.IndexFunc(issues, func(s string) bool { return strings.HasPrefix(s, "sleeps by itself") })
	if i < 0 {
		d.ok("node.sleep", "does not sleep by itself on mains power"+lid)
		return
	}
	d.warn("node.sleep", issues[i]+lid, "sudo pmset -c sleep 0")
}

// checkSecrets compares the names the jobs of this project ask for with those
// this node has. Values are never shown.
func (a *App) checkSecrets(d *diagnosis) {
	root, err := config.FindRoot(a.Cwd)
	if err != nil {
		return
	}
	p, valid := validProject(root)
	if !valid {
		return // nothing of such a file is shown: project.file fails
	}
	wanted := slices.Clone(p.SetupSecrets)
	for _, job := range p.Jobs {
		wanted = append(wanted, job.SecretNames()...)
	}
	slices.Sort(wanted)
	wanted = slices.Compact(wanted)
	path := filepath.Join(a.secretsDir(), p.Name+".env")
	have, err := agent.LoadSecrets(path)
	if err != nil {
		d.fail("node.secrets", err.Error(), "correct the lines of "+path+", then: chmod 600 "+word(path))
		return
	}
	missing := slices.DeleteFunc(slices.Clone(wanted), func(n string) bool { _, ok := have[n]; return ok })
	switch {
	case len(missing) > 0:
		d.warn("node.secrets", "jobs that need "+strings.Join(missing, ", ")+" cannot run here",
			"add a NAME=value line for each to "+path+", mode 600")
	case len(wanted) == 0:
		d.ok("node.secrets", "this project asks for none")
	default:
		d.ok("node.secrets", "has "+strings.Join(wanted, ", "))
	}
}
