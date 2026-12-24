package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
)

func (l *local) agentFile() string { return filepath.Join(l.app.Home, "agent", "config.yaml") }

func (l *local) says(only string) {
	l.t.Helper()
	l.want(model.ExitOK, "agent", "only")
	want := "this computer runs only the jobs of " + only + "\n"
	if only == "" {
		want = "this computer runs the jobs of everybody\n"
	}
	if l.out.String() != want {
		l.t.Errorf("%q, want %q", l.out, want)
	}
}

func TestAgentOnlyShowsAndChangesTheList(t *testing.T) {
	l := newLocal(t)
	l.want(model.ExitConfig, "agent", "only")
	contains(t, l.errs.String(), "not a node yet")
	const before = "# this computer\ncoordinator: https://127.0.0.1:1 # the big one\ntoken: t\n# about the code\ncode: c\n"
	write(t, l.agentFile(), before, 0o600)
	l.says("")

	l.want(model.ExitOK, "agent", "only", "bob,ana,bob")
	if strings.Contains(l.errs.String(), "resume") || l.out.String() != "this computer runs only the jobs of ana, bob\n" {
		t.Errorf("%s%s", l.out, l.errs)
	}
	if got := read(t, l.agentFile()); got != strings.Replace(before, "token:", "only: [ana, bob]\ntoken:", 1) {
		t.Errorf("file %q", got)
	}
	private(t, l.agentFile())
	l.want(model.ExitOK, "agent", "only", "ana")
	if strings.Contains(l.errs.String(), "resume") {
		t.Errorf("a shorter list: %s", l.errs)
	}

	// Who lets in somebody new is told who gives the node back.
	l.want(model.ExitOK, "agent", "only", "ana,bob")
	contains(t, l.errs.String(), "within a minute this node stops getting jobs; when \"stormo status\" says draining, an administrator runs: stormo node resume <name>\n")
	write(t, filepath.Join(l.app.Home, "agent", "name"), "ana-pc\n", 0o600)
	l.want(model.ExitOK, "agent", "only", "--common")
	contains(t, l.errs.String(), "stormo node resume ana-pc")
	if got := read(t, l.agentFile()); got != before {
		t.Errorf("file %q", got)
	}
	l.says("")

	for _, wrong := range [][]string{{"Ana"}, {""}, {"ana,"}, {"ana", "bob"}, {"ana", "--common"}, {"--only", "ana"}} {
		l.want(model.ExitConfig, append([]string{"agent", "only"}, wrong...)...)
	}
	unlock, err := platform.TryLock(filepath.Join(l.app.Home, "agent", "config.lock"))
	if err != nil {
		t.Fatal(err)
	}
	l.want(model.ExitConfig, "agent", "only", "ana")
	contains(t, l.errs.String(), "run this again")
	unlock()
	if got := read(t, l.agentFile()); got != before {
		t.Errorf("a refused command changed the file: %q", got)
	}

	// The lines around the list stay, however it is written.
	const top, end = "# a node\ncoordinator: https://127.0.0.1:1\n\n# only mine\n", "\n# the secret\ntoken:   t  # keep\n"
	for _, list := range []string{"only: # for now\n  - ana\n  - bob\n", "only: [ana]\n", "only: [\n  ana,\n  bob\n]\n", "only:\n- ana\n", "\"only\": [ana,\n  bob]\n"} {
		write(t, l.agentFile(), top+list+end, 0o600)
		l.want(model.ExitOK, "agent", "only", "carl")
		if got := read(t, l.agentFile()); got != top+"only: [carl]\n"+end {
			t.Errorf("%q: file %q", list, got)
		}
		write(t, l.agentFile(), top+list+end, 0o600)
		l.want(model.ExitOK, "agent", "only", "--common")
		if got := read(t, l.agentFile()); got != top+end {
			t.Errorf("%q: file %q", list, got)
		}
	}
	l.want(model.ExitOK, "agent", "only", "123,null,ana") // names all the same
	l.says("123, ana, null")
	// Where that cannot be done nothing is.
	const flow = "{coordinator: 'https://127.0.0.1:1', token: t, only: [ana]}\n"
	write(t, l.agentFile(), flow, 0o600)
	l.want(model.ExitConfig, "agent", "only", "--common")
	contains(t, l.errs.String(), "by hand")
	if got := read(t, l.agentFile()); got != flow {
		t.Errorf("file %q", got)
	}
}

// A list that says nothing, or cannot be read, is not taken for none.
func TestUnclearListIsNotEverybody(t *testing.T) {
	l := newLocal(t)
	const rest = "coordinator: https://127.0.0.1:1\ntoken: t\n"
	for _, line := range []string{"only:", "only: []", "only: ~", "only: ana", "only: ['']", "only: [Ana]", "only: {ana: 1}", "onlyx: [ana]", "only: [ana]\nonly: [bob]", "only: [ana"} {
		write(t, l.agentFile(), rest+line+"\n", 0o600)
		for _, args := range [][]string{{"agent"}, {"agent", "only"}, {"agent", "only", "--common"}} {
			l.want(model.ExitConfig, args...)
			contains(t, l.errs.String(), l.agentFile())
		}
		if got := read(t, l.agentFile()); got != rest+line+"\n" {
			t.Errorf("changed: %q", got)
		}
	}
	write(t, l.agentFile(), rest+"only: [ana]\n", 0o644)
	l.want(model.ExitConfig, "agent")
	contains(t, l.errs.String(), "chmod 600")
}

// A disk that is full, or an editor that crashes, can leave the beginning of a file.
// None of these is a node with another list, nor tells a join of one.
func TestCutFileIsNotAnotherList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	want := []string{"ana", "bob"}
	cfg := agentConfig{Coordinator: "https://127.0.0.1:1", Fingerprint: fingerprint, Token: newToken(), Code: newToken()}
	common := cfg
	cfg.Only = want
	for name, make := range map[string]func() error{
		"a join": func() error { return writeYAML(path, cfg) },
		"agent only": func() error {
			if err := writeYAML(path, common); err != nil {
				return err
			}
			return writeOnly(path, want)
		},
		"agent only, with comments": func() error {
			write(t, path, "# a node\ncoordinator: https://127.0.0.1:1\n\n# the secret,\n# of this node\ntoken: t\n", 0o600)
			return writeOnly(path, want)
		},
	} {
		if err := make(); err != nil {
			t.Fatal(err)
		}
		whole := read(t, path)
		for i := range len(whole) + 1 {
			write(t, path, whole[:i], 0o600)
			got, err := loadAgentConfig(path)
			if err == nil && !slices.Equal(got.Only, want) || i == len(whole) && err != nil {
				t.Errorf("%s: %q is valid with the list %q, %v", name, whole[:i], got.Only, err)
			}
			if only, err := listAtJoin(nil, nil, path); err == nil && !slices.Equal(only, want) {
				t.Errorf("%s: a join takes %q for the list %q", name, whole[:i], only)
			}
		}
		if name == "agent only, with comments" && !strings.Contains(whole, "\n\nonly: [ana, bob]\n# the secret,\n# of this node\ntoken: t\n") {
			t.Errorf("%s", whole)
		}
	}
}

// While one person sends jobs nobody is asked whose a node is; from the second on
// it must be said.
func TestEnrollSaysWhoseJobs(t *testing.T) {
	w := newWorld(t)
	w.as("eve", "viewer") // sends none
	w.want(model.ExitOK, "node", "enroll", "n1")
	contains(t, w.errs.String(), "n1 will take the jobs of everybody")
	if got := parse(t, w.out.String()).Only; got != "" {
		t.Errorf("only %q", got)
	}

	// ana and ana.agent are one person, local another.
	w.as("ana", "user")
	w.as("ana.agent", "user")
	out := filepath.Join(t.TempDir(), "n2.access")
	w.want(model.ExitConfig, "node", "enroll", "n2", "--replace", "--out", out)
	contains(t, w.errs.String(), "(ana, local)", "\n  of some people only: stormo node enroll n2 --replace --out "+out+" --only NAMES\n",
		"\n  of everybody: stormo node enroll n2 --replace --out "+out+" --common\n")
	if w.count("POST /v1/nodes/enroll") != 1 {
		t.Error("a string was made all the same")
	}
	w.want(model.ExitOK, "node", "enroll", "n2", "--common")
	contains(t, w.errs.String(), "everybody")
	w.want(model.ExitOK, "node", "enroll", "n2", "--only", "bob,ana")
	contains(t, w.errs.String(), "n2 will take only the jobs of ana, bob")
	contains(t, w.out.String(), "&only=ana,bob#")
	if got := parse(t, w.out.String()).Only; got != "ana,bob" {
		t.Errorf("only %q", got)
	}
	w.want(model.ExitConfig, "node", "enroll", "n2", "--only", "ana", "--common")
	w.want(model.ExitConfig, "node", "enroll", "n2", "--only", "Ana")
	w.want(model.ExitConfig, "node", "enroll", "n2", "--only", "")

	// The list of the present node goes on with the one that takes its place.
	info := nodeInfo(context.Background())
	info.Limits.Only = []string{"ana"}
	if s := w.node(w.enroll("n3"), "/v1/agent/heartbeat", api.HeartbeatRequest{Info: info}, nil); s != 200 {
		t.Fatal(s)
	}
	w.want(model.ExitOK, "node", "enroll", "n3", "--replace")
	if got := parse(t, w.out.String()).Only; got != "ana" {
		t.Errorf("only %q", got)
	}
	w.idle("n4") // everybody's: that has to be said again
	w.want(model.ExitConfig, "node", "enroll", "n4", "--replace")

	// Revoked, ana sends nothing more.
	w.want(model.ExitOK, "token", "revoke", "ana")
	w.want(model.ExitOK, "token", "revoke", "ana.agent")
	w.want(model.ExitOK, "node", "enroll", "n5")

	// It cannot be known who is there.
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.URL.Path == "/v1/tokens" {
			rw.Header().Set(api.HeaderProtocol, "1")
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		real.ServeHTTP(rw, r)
	})
	w.want(model.ExitConfig, "node", "enroll", "n6")
	contains(t, w.errs.String(), "stormo node enroll n6 --only NAMES", "stormo node enroll n6 --common")
}

// joins runs an agent until it has started, and stops it.
func (l *local) joins(args ...string) string {
	l.t.Helper()
	stop := l.started(append([]string{"agent"}, args...)...)
	eventually(l.t, "the start: "+strings.Join(args, " "), func() bool { return strings.Contains(l.errs.String(), "this computer runs") })
	stop()
	return l.errs.String()
}

func TestJoinDecidesWhoseJobs(t *testing.T) {
	w := newWorld(t)
	invite := func(args ...string) string {
		t.Helper()
		w.want(model.ExitOK, append([]string{"node", "enroll", "n1", "--replace"}, args...)...)
		return strings.TrimSpace(w.out.String())
	}
	joined := func() int { return w.count("POST /v1/agent/join") }
	n := newLocal(t)

	contains(t, n.joins("--join", invite("--only", "ana")), "this computer runs only the jobs of ana\n")
	contains(t, read(t, n.agentFile()), "\nonly:\n    - ana\n")
	private(t, n.agentFile())
	if n.app.nodeName() != "n1" {
		t.Errorf("name %q", n.app.nodeName())
	}
	// Joining again never opens it.
	contains(t, n.joins("--join", invite("--common")), "only the jobs of ana\n")
	contains(t, n.joins("--join", invite("--only", "ana")), "only the jobs of ana\n")

	// Two choices: nothing is used up, and both are named.
	other, before := invite("--only", "bob"), joined()
	n.want(model.ExitConfig, "agent", "--join", other)
	contains(t, n.errs.String(), "only the jobs of ana", "those of bob", "--only ana or --only bob")
	if joined() != before {
		t.Error("the code was used")
	}
	n.says("ana")
	contains(t, n.joins("--join", other, "--only", "carl"), "only the jobs of carl\n") // typed: it wins
	if joined() != before+1 {
		t.Errorf("%d joins", joined()-before)
	}

	// The same command again, as a service runs it: the file counts, and what is
	// typed cannot undo a later choice.
	n.want(model.ExitOK, "agent", "only", "dave")
	contains(t, n.joins("--join", other), "only the jobs of dave\n")
	n.want(model.ExitConfig, "agent", "--join", other, "--only", "carl")
	contains(t, n.errs.String(), "has joined already", "stormo agent only carl")
	n.says("dave")

	// A file that cannot be read may hold a list.
	good := read(t, n.agentFile())
	for name, bad := range map[string]string{"broken": good + "\t: [\n", "cut off": "", "empty list": strings.Replace(good, "[dave]", "[]", 1)} {
		write(t, n.agentFile(), bad, 0o600)
		before := joined()
		n.want(model.ExitConfig, "agent", "--join", invite("--common"))
		contains(t, n.errs.String(), "cannot tell whose jobs", "--only NAMES")
		if joined() != before || read(t, n.agentFile()) != bad {
			t.Errorf("%s: the code was used, or the file changed", name)
		}
	}
	contains(t, n.joins("--join", invite("--common"), "--only", "dave"), "only the jobs of dave\n")
	// Where only the rest is wrong the list is known.
	write(t, n.agentFile(), "only: [dave]\ncoordinator: nowhere\ntoken: t\n", 0o600)
	contains(t, n.joins("--join", invite("--common")), "only the jobs of dave\n")
}

// A join that was stopped goes on with the choice that was typed for it, also if
// the command is repeated without.
func TestInterruptedJoinKeepsTheChoice(t *testing.T) {
	w := newWorld(t)
	n, access := w.newNode("n1")
	w.setIntercept(func(_ http.ResponseWriter, r *http.Request, real http.Handler) {
		real.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	})
	stop := n.started("agent", "--join", access.String(), "--only", "ana")
	eventually(t, "a lost answer", func() bool { return strings.Contains(n.errs.String(), "trying again") })
	// Meanwhile nobody changes the file that the join will write.
	other := newLocal(t)
	other.app.Home = n.app.Home
	write(t, n.agentFile(), "coordinator: https://127.0.0.1:1\ntoken: t\n", 0o600)
	other.want(model.ExitConfig, "agent", "only", "bob")
	contains(t, other.errs.String(), "run this again")
	stop()
	w.setIntercept(nil)

	write(t, n.agentFile(), "coordinator: https://127.0.0.1:1\ntoken: t\nonly: [bob]\n", 0o600)
	n.want(model.ExitConfig, "agent", "--join", access.String())
	contains(t, n.errs.String(), "bob", "ana", "--only NAMES")
	if err := os.Remove(n.agentFile()); err != nil {
		t.Fatal(err)
	}
	contains(t, n.joins("--join", access.String()), "only the jobs of ana\n")
	n.says("ana")
}

// The agent takes its list from the file, also after a change while it runs.
func TestRunningAgentFollowsTheFile(t *testing.T) {
	w := newWorld(t)
	n, access := w.newNode("n1")
	defer n.started("agent", "--join", access.String(), "--only", "local", "--min-free-disk", "0", "--max-load", "1000", "--min-free-memory", "0")()
	eventually(t, "the node", func() bool { return w.count("POST /v1/agent/poll") > 0 })
	w.want(model.ExitOK, "run", "lint")
	owner := newLocal(t)
	owner.app.Home = n.app.Home
	owner.want(model.ExitOK, "agent", "only", "ana")
	w.want(model.ExitRunning, "run", "lint", "--fresh", "--detach")
	eventually(t, "the refusal", func() bool {
		return strings.Contains(n.errs.String(), "job not started: this node takes only the jobs of ana")
	})
}

// A job can read the token of an administrator where the coordinator runs.
func TestOpenNodeOnTheComputerOfTheCoordinator(t *testing.T) {
	const danger = "can become its administrator"
	s := newLocal(t)
	data := filepath.Join(s.app.Home, "server")
	stop := s.started("server", "--listen", "127.0.0.1:0")
	defer func() { stop() }()
	s.listening(data)
	c := newLocal(t)
	c.app.Home = s.app.Home
	c.app.Stdin = strings.NewReader(read(t, filepath.Join(data, "access")))
	c.want(model.ExitOK, "connect", "-")
	c.want(model.ExitOK, "node", "enroll", "n1")
	access := strings.TrimSpace(c.out.String())
	contains(t, c.joins("--join", access), "this computer runs the jobs of everybody\n")

	old := doctorLimit
	t.Cleanup(func() { doctorLimit = old })
	doctorLimit = 2 * time.Second
	c.app.Cwd = t.TempDir()
	check := func(want string, says ...string) {
		t.Helper()
		c.run("doctor", "--json")
		contains(t, c.out.String(), `"id":"node.only","status":"`+want+`"`)
		contains(t, c.out.String(), says...)
	}
	check("ok", "the jobs of everybody")
	c.want(model.ExitOK, "token", "create", "local.2", "--role", "user")
	check("ok")
	c.want(model.ExitOK, "token", "create", "prometheus", "--role", "viewer") // it sends no jobs
	check("ok")
	c.want(model.ExitOK, "token", "create", "ana", "--role", "user")
	check("warn", "the jobs of everybody", danger, "others with an access: ana", "stormo agent only local")
	c.want(model.ExitOK, "agent", "only", "local")
	if strings.Contains(c.errs.String(), "administrator of") {
		t.Errorf("%s", c.errs)
	}
	check("ok", "only the jobs of local")
	if strings.Contains(c.joins("--join", access), "administrator of") {
		t.Errorf("%s", c.errs)
	}
	c.want(model.ExitOK, "agent", "only", "--common")
	contains(t, c.errs.String(), openWarning+"local: stormo agent only local\n")
	stop()
	stop = func() int { return 0 }
	check("warn", "not known")
}

// beside puts a common node in the home of w, where its coordinator has its data.
func beside(t *testing.T) *world {
	w := newWorld(t)
	write(t, filepath.Join(w.app.Home, "server", "access"), w.access().String()+"\n", 0o600)
	write(t, w.agentFile(), "coordinator: "+w.url+"\nfingerprint: "+fingerprint+"\ntoken: "+w.enroll("n1")+"\n", 0o600)
	return w
}

const openWarning = "stormo: if somebody else can send jobs (see: stormo token list), those that run here can make them administrator of the coordinator on this computer. " +
	"To take only the jobs you send as "

// The agent warns once it knows that somebody else can send jobs, or that this
// cannot be known. It never waits for that.
func TestAgentWarnsOnlyIfSomebodyElseCanSendJobs(t *testing.T) {
	w := beside(t)
	asked := func() int { return w.count("GET /v1/tokens") }
	n := newLocal(t)
	n.app.Home = w.app.Home
	alone := func() {
		t.Helper()
		before := asked()
		stop := n.started("agent")
		eventually(t, "the question", func() bool { return asked() > before })
		time.Sleep(200 * time.Millisecond) // for the answer
		stop()
		if strings.Contains(n.errs.String(), "administrator") || asked() != before+1 {
			t.Errorf("asked %d times: %s", asked()-before, n.errs)
		}
	}
	alone()
	w.want(model.ExitOK, "token", "create", "prometheus", "--role", "viewer")
	w.want(model.ExitOK, "token", "create", "local.2", "--role", "user")
	alone()
	warned := func(as string) {
		t.Helper()
		want := openWarning + as + ": stormo agent only " + as + "\n"
		stop := n.started("agent")
		eventually(t, "the warning for "+as, func() bool { return strings.Contains(n.errs.String(), want) })
		stop()
		if got := strings.Count(n.errs.String(), "administrator"); got != 1 {
			t.Errorf("warned %d times: %s", got, n.errs)
		}
	}

	// The coordinator is starting too: the agent works meanwhile, and asks again.
	w.want(model.ExitOK, "token", "create", "ana", "--role", "user")
	var mu sync.Mutex
	refused, polled := 0, w.count("POST /v1/agent/poll")
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.URL.Path == "/v1/tokens" {
			mu.Lock()
			first := refused < 3
			refused++
			mu.Unlock()
			if first || w.count("POST /v1/agent/poll") == polled {
				panic(http.ErrAbortHandler)
			}
		}
		real.ServeHTTP(rw, r)
	})
	warned("local")

	// Refused, it cannot know.
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.URL.Path == "/v1/tokens" {
			rw.Header().Set(api.HeaderProtocol, "1")
			rw.WriteHeader(http.StatusForbidden)
			return
		}
		real.ServeHTTP(rw, r)
	})
	warned("local")
	w.setIntercept(nil)

	// The name is of the client of this home: with another one its jobs would stop.
	w.want(model.ExitOK, "token", "create", "root.mac", "--role", "admin")
	n.app.Stdin = strings.NewReader(w.out.String())
	n.want(model.ExitOK, "connect", "--replace", "-")
	warned("root")
	n.want(model.ExitOK, "agent", "only", "root")
	before := asked()
	if n.joins(); asked() != before || strings.Contains(n.errs.String(), "administrator") {
		t.Errorf("with a list: %s", n.errs)
	}
}

// Another person gets an access: that is the moment that counts.
func TestTokenCreateWarnsBesideACommonNode(t *testing.T) {
	w := beside(t)
	create := func(warns bool, args ...string) {
		t.Helper()
		w.want(model.ExitOK, append([]string{"token", "create"}, args...)...)
		if got := strings.Contains(w.errs.String(), openWarning+"local: stormo agent only local\n"); got != warns {
			t.Errorf("%v: warned %v: %s", args, got, w.errs)
		}
	}
	create(false, "local.2", "--role", "user")
	create(false, "prometheus", "--role", "viewer")
	create(true, "ana", "--role", "user")
	create(true, "root", "--role", "admin")

	file := w.agentFile()
	node := read(t, file)
	write(t, file, node+"only: [local]\n", 0o600)
	create(false, "bob", "--role", "user")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	create(false, "carl", "--role", "user")
	write(t, file, node, 0o600)
	if err := os.Remove(filepath.Join(w.app.Home, "server", "access")); err != nil {
		t.Fatal(err)
	}
	create(false, "dave", "--role", "user") // the coordinator is elsewhere

	// Also without asking the coordinator.
	s := newLocal(t)
	data := filepath.Join(s.app.Home, "server")
	stop := s.started("server", "--listen", "127.0.0.1:0")
	s.listening(data)
	stop()
	write(t, s.agentFile(), node, 0o600)
	s.want(model.ExitOK, "token", "create", "ana", "--role", "user", "--data", data)
	contains(t, s.errs.String(), openWarning+"local: stormo agent only local\n")
}

// Who gives a node back sees whose jobs it takes now, also if its list has grown
// while it was drained by hand.
func TestResumeSaysWhoseJobs(t *testing.T) {
	w := newWorld(t)
	token := w.enroll("n1")
	for _, c := range []struct {
		only []string
		want string
	}{{[]string{"ana"}, "node n1: resumed, only for the jobs of ana\n"}, {nil, "node n1: resumed, for the jobs of everybody\n"}} {
		w.want(model.ExitOK, "node", "drain", "n1")
		info := nodeInfo(context.Background())
		info.Limits.Only = c.only
		if s := w.node(token, "/v1/agent/heartbeat", api.HeartbeatRequest{Info: info}, nil); s != 200 {
			t.Fatal(s)
		}
		w.want(model.ExitOK, "node", "resume", "n1")
		if w.out.String() != c.want {
			t.Errorf("%q, want %q", w.out, c.want)
		}
		// Too early, as right after "stormo agent only": nothing was given back.
		w.want(model.ExitOK, "node", "resume", "n1")
		early := strings.NewReplacer("resumed, only for", "was not drained; it takes only", "resumed, for", "was not drained; it takes").Replace(c.want)
		if w.out.String() != early {
			t.Errorf("%q, want %q", w.out, early)
		}
	}

	// Several at once: one of them gives it back.
	w.want(model.ExitOK, "node", "drain", "n1")
	var all sync.WaitGroup
	clients := make([]*local, 8)
	for i := range clients {
		clients[i] = newLocal(t)
		clients[i].configure(w.url, "")
		all.Go(func() { clients[i].run("node", "resume", "n1") })
	}
	all.Wait()
	given := 0
	for _, c := range clients {
		switch c.out.String() {
		case "node n1: resumed, for the jobs of everybody\n":
			given++
		case "node n1: was not drained; it takes the jobs of everybody\n":
		default:
			t.Errorf("%q %q", c.out, c.errs)
		}
	}
	if given != 1 {
		t.Errorf("resumed %d times", given)
	}

	w.enroll("n2") // it has not said yet whose jobs it takes
	w.want(model.ExitOK, "node", "resume", "n2")
	if w.out.String() != "node n2: was not drained\n" {
		t.Errorf("%q", w.out)
	}
	// A coordinator of 0.1.0 answers without a word.
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		real.ServeHTTP(httptest.NewRecorder(), r)
		rw.Header().Set(api.HeaderProtocol, "1")
		rw.WriteHeader(http.StatusNoContent)
	})
	w.want(model.ExitOK, "node", "resume", "n1")
	if w.out.String() != "node n1: resumed\n" {
		t.Errorf("%q", w.out)
	}
}
