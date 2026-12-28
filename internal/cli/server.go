package cli

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lorexoff/stormo/internal/agent"
	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/server"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// The files of Stormo that hold a secret of its own. One more goes in ownSecrets
// too: a test looks for those that were forgotten.
const (
	apiTokenName = server.APITokenName // in the data directory of the server
	accessName   = server.AccessName   // there too, with tlsid.KeyName
	joiningName  = "joining.yaml"      // next to the configuration of the agent, during a join
)

func (a *App) agentConfigPath() string { return filepath.Join(a.Home, "agent", "config.yaml") }

// secretWord is what tokens, codes and the lines of a key look like. It takes
// fingerprints too, which does no harm.
var secretWord = regexp.MustCompile(`[0-9A-Za-z+/=_-]{40,}`)

// ownSecrets returns what a job on this machine must not show. The files are not
// parsed: a job can print them whatever is wrong with them. One that cannot be
// read is skipped: the job runs as the same user and cannot read it either.
// Not covered: a server with another --data or with the user's own key. No token
// is too short to be found: readToken refuses those not made by Stormo.
func (a *App) ownSecrets() []string {
	data, agentConfig := filepath.Join(a.Home, "server"), a.agentConfigPath()
	var all []string
	for _, path := range []string{
		a.configPath(), agentConfig, filepath.Join(filepath.Dir(agentConfig), joiningName),
		filepath.Join(data, apiTokenName), filepath.Join(data, accessName), filepath.Join(data, tlsid.KeyName),
	} {
		b, _ := nowait.ReadFile(path) // the files of Stormo, which a job can replace
		all = append(all, secretWord.FindAllString(string(b), -1)...)
	}
	return all
}

// A client can leave a connection it never used, which the server counts as busy
// for 5 s. What is still open after this is cut; uploads are sent again.
const shutdownLimit = 2 * time.Second

// checkListen makes sure that there will be an address to give to others: url,
// or listen if it names one.
func checkListen(listen, url string) error {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("--listen %q: it must be address:port", listen)
	}
	if ip := net.ParseIP(host); url == "" && (host == "" || ip != nil && ip.IsUnspecified()) {
		return fmt.Errorf("--listen %s accepts connections on every address: add --url host:port, the address that clients and nodes use", listen)
	}
	if url != "" {
		if _, err := tlsid.ParseHosts(url); err != nil {
			return fmt.Errorf("--url %q: %w", url, err)
		}
	}
	return nil
}

// address is where others reach the listener. The port may have been chosen by
// the system.
func address(url, listen string, addr net.Addr) string {
	if url != "" {
		return url
	}
	host, _, _ := net.SplitHostPort(listen) // checked before
	_, port, _ := net.SplitHostPort(addr.String())
	return net.JoinHostPort(host, port)
}

// told is what the answers of the coordinator give as its addresses: those of
// --url, then those of --listen, or all of this machine if it listens on every one.
// Core.Tell leaves out those of no use to others.
func told(ctx context.Context, urls []string, listen string, addr net.Addr) []string {
	host, _, _ := net.SplitHostPort(listen) // checked before
	_, port, _ := net.SplitHostPort(addr.String())
	hosts := []string{host}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		hosts = platform.LocalHosts(ctx)
	}
	all := slices.Clone(urls)
	for _, h := range hosts {
		all = append(all, net.JoinHostPort(h, port))
	}
	return all
}

// noticeLoopback says that an access string with such an address is of no use
// to other machines.
func (a *App) noticeLoopback(address string) {
	host, _, err := net.SplitHostPort(address)
	if ip := net.ParseIP(host); err == nil && (host == "localhost" || ip != nil && ip.IsLoopback()) {
		a.notice("access strings give %s, which works on this machine only: for other machines start the server "+
			"with --listen (for example --listen :7711) and --url, the address they use", address)
	}
}

// writeAccess keeps the file up to date with the options of the server.
func writeAccess(path string, access tlsid.Access) error {
	content := access.String() + "\n"
	if old, err := readPrivate(path); err == nil && string(old) == content {
		return nil
	}
	return archive.WriteAtomic(path, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, content)
		return err
	})
}

// certificate returns the user's own one, or else that of the data directory
// with its fingerprint: only that one is not known to anybody.
func certificate(data, certFile, keyFile string) (cert tls.Certificate, fingerprint string, err error) {
	if certFile != "" {
		cert, err = loadOwn(certFile, keyFile)
		return cert, "", err
	}
	if cert, err = tlsid.LoadOrCreate(data); err != nil {
		return cert, "", err
	}
	return cert, tlsid.Fingerprint(cert.Leaf), nil
}

// apiToken reads the token of the coordinator, creating it the first time.
func apiToken(path string) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: the user names the data directory
		// Written apart and linked: never half, never over another one.
		f, err := os.CreateTemp(filepath.Dir(path), ".api-token-*") // mode 0600
		if err != nil {
			return "", err
		}
		defer func() { _ = os.Remove(f.Name()) }() //nolint:gosec // G703: the user names the data directory
		_, err = f.WriteString(newToken() + "\n")
		if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
			return "", err
		}
		if err := os.Link(f.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return readToken(path)
}

func readToken(path string) (string, error) {
	b, err := readPrivate(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(b))
	// Of those that a person makes up, ownSecrets would not hide the short ones.
	if secretWord.FindString(token) != token || token == "" {
		return "", fmt.Errorf("%s does not hold a token made by stormo: delete it and start the server again, which makes a strong one; "+
			"clients then connect with the new access string: stormo connect --replace -", path)
	}
	return token, nil
}

type serverFlags struct {
	listen, data, url, certFile, keyFile  string
	keepSnapshots, keepFiles, keepHistory time.Duration // 0: the default of the server
}

func (a *App) serverFlags(name string) (*flag.FlagSet, *serverFlags) {
	fl, f := flags(name), &serverFlags{}
	fl.StringVar(&f.listen, "listen", "127.0.0.1:7711", "")
	fl.StringVar(&f.data, "data", filepath.Join(a.Home, "server"), "")
	fl.StringVar(&f.url, "url", "", "")
	fl.StringVar(&f.certFile, "tls-cert", "", "")
	fl.StringVar(&f.keyFile, "tls-key", "", "")
	durationFlag(fl, "keep-snapshots", &f.keepSnapshots)
	durationFlag(fl, "keep-files", &f.keepFiles)
	durationFlag(fl, "keep-history", &f.keepHistory)
	return fl, f
}

func (f *serverFlags) check() error {
	if err := checkListen(f.listen, f.url); err != nil {
		return err
	}
	if (f.certFile == "") != (f.keyFile == "") {
		return errors.New("--tls-cert and --tls-key go together")
	}
	// Less could take from a client what it has not fetched yet.
	for name, d := range map[string]time.Duration{"snapshots": f.keepSnapshots, "files": f.keepFiles, "history": f.keepHistory} {
		if d != 0 && d < 24*time.Hour {
			return fmt.Errorf("--keep-%s: at least 1d", name)
		}
	}
	// A job that is forgotten holds on to nothing.
	if cmp.Or(f.keepHistory, 180*24*time.Hour) < cmp.Or(f.keepSnapshots, 7*24*time.Hour) {
		return errors.New("--keep-history must not be shorter than --keep-snapshots")
	}
	return nil
}

func (a *App) server(ctx context.Context, name string, args []string) int {
	fl, f := a.serverFlags(name)
	if _, code, done := a.parse(fl, args, 0); done {
		return code
	}
	if err := f.check(); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	a.keepLogSmall(ctx)
	if err := os.MkdirAll(f.data, 0o700); err != nil { //nolint:gosec // G703: the user names the data directory
		return a.fail(model.ExitConfig, err)
	}
	tokenFile := filepath.Join(f.data, apiTokenName)
	_, err := os.Lstat(tokenFile) //nolint:gosec // G703: the user names the data directory
	firstStart := errors.Is(err, fs.ErrNotExist)
	token, err := apiToken(tokenFile)
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	logger := slog.New(slog.NewTextHandler(a.Stderr, nil))
	core, err := server.NewCore(server.Config{DataDir: f.data, APIToken: token, Log: logger, Version: a.release(),
		KeepSnapshots: f.keepSnapshots, KeepFiles: f.keepFiles, KeepHistory: f.keepHistory})
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	defer func() {
		if err := core.Close(); err != nil {
			a.notice("close: %v", err)
		}
	}()
	cert, fingerprint, err := certificate(f.data, f.certFile, f.keyFile)
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	identity := tlsid.ServerConfig(cert)
	if f.certFile != "" {
		own, err := newOwnCert(f.certFile, f.keyFile, logger)
		if err != nil {
			return a.fail(model.ExitConfig, err)
		}
		identity.Certificates, identity.GetCertificate = nil, own.get
	}
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", f.listen)
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	urls, _ := tlsid.ParseHosts(f.url) // checked before; none without --url
	var first string
	var also []string
	if len(urls) > 0 {
		first, also = urls[0], urls[1:]
	}
	access := tlsid.Access{Host: address(first, f.listen, l.Addr()), Also: strings.Join(also, ","), Fingerprint: fingerprint, Secret: token}
	core.Announce(access.Host, access.Fingerprint, also...)
	accessFile := filepath.Join(f.data, accessName)
	if err := writeAccess(accessFile, access); err != nil {
		_ = l.Close()
		return a.fail(model.ExitConfig, err)
	}
	if core.LocalValid() {
		a.notice("API token in %s", tokenFile)
		a.notice("access string of the administrator, for you only, in %s: stormo connect - < %s", accessFile, word(accessFile))
		a.notice("the others get theirs from: stormo token create <name> --role user")
	} else {
		a.notice("access local is revoked: the token in %s opens nothing. If no admin access is left: stormo token create <name> --role admin --data %s",
			tokenFile, word(f.data))
	}
	if fingerprint != "" {
		a.notice("certificate fingerprint %s", fingerprint)
	}
	if firstStart {
		a.noticeLoopback(access.Host)
	}
	a.notice("listening on https://%s", l.Addr())

	// Before anybody, the scheduler too, can write in the database.
	state := live.Server{Process: live.Self(a.release())}
	if err := live.WriteServer(a.Home, state); err != nil {
		a.notice("cannot write a file for \"stormo update\", which will not know how the server is: %v", err)
	}

	scheduling, stopScheduling := context.WithCancel(ctx)
	defer stopScheduling()
	scheduled := make(chan error, 1)
	go func() { scheduled <- core.Run(scheduling) }()

	// Addresses change while the server runs: they are read again, not for each request.
	core.Tell(told(ctx, urls, f.listen, l.Addr()))
	go func() {
		for sleep(scheduling, time.Minute) {
			core.Tell(told(scheduling, urls, f.listen, l.Addr()))
		}
	}()

	var telling sync.WaitGroup
	defer telling.Wait()
	telling.Go(func() {
		for !core.Ready(scheduling) {
			if !sleep(scheduling, 100*time.Millisecond) {
				return
			}
		}
		state.Ready = true
		for live.WriteServer(a.Home, state) != nil && sleep(scheduling, time.Minute) {
		} // the disk can have room later
	})

	code := model.ExitOK
	refused := &handshakeLog{log: logger, every: time.Minute}
	defer refused.flush()
	if err := serve(ctx, tls.NewListener(l, identity), server.Handler(core), log.New(refused, "", 0)); err != nil {
		code = a.fail(model.ExitInfra, err)
	}
	stopScheduling()
	if err := <-scheduled; err != nil {
		a.notice("scheduler: %v", err)
	}
	return code
}

// serverBackup copies the data of the coordinator of this machine.
func (a *App) serverBackup(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	data := fl.String("data", filepath.Join(a.Home, "server"), "")
	withFiles := fl.Bool("with-files", false, "")
	pos, code, done := a.parse(fl, args, 1)
	if done {
		return code
	}
	file := a.absolute(pos[0])
	if err := server.Backup(ctx, a.absolute(*data), file, *withFiles, time.Now); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	what := "the database, with hashes of tokens and no token"
	if *withFiles {
		what = "the whole data, the API token and the key included: keep it private"
	}
	a.notice("backup in %s: %s", file, what)
	if !*withFiles {
		a.notice("not in it: the code, logs and artifacts of the jobs, the API token, the key. After a restore the jobs that waited or ran " +
			"fail for lack of their code: submit again those you need. --with-files keeps all of it")
	}
	return model.ExitOK
}

// serve serves until ctx ends or the listener fails, and returns only when no
// handler is running any more: what they use can be closed then.
func serve(ctx context.Context, l net.Listener, h http.Handler, errorLog *log.Logger) error {
	// Cancelling the requests ends the open polls.
	requests, endRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer endRequests()
	var mu sync.Mutex
	var running sync.WaitGroup
	closing := false
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if closing {
				mu.Unlock()
				panic(http.ErrAbortHandler)
			}
			running.Add(1)
			mu.Unlock()
			defer running.Done()
			h.ServeHTTP(w, r)
		}),
		BaseContext:       func(net.Listener) context.Context { return requests },
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    16 << 10,        // the longest has the path of an artifact, 3 KiB when escaped
		IdleTimeout:       2 * time.Minute, // no read or write limit: polls are long, and the handler limits the bodies
		ErrorLog:          errorLog,
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()

	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
	}
	endRequests()
	stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownLimit)
	defer cancel()
	if srv.Shutdown(stopping) != nil {
		_ = srv.Close() // transfers still going on are cut
	}
	mu.Lock()
	closing = true
	mu.Unlock()
	running.Wait()
	return err
}

// agentConfig is <home>/agent/config.yaml: what this machine needs as a node.
type agentConfig struct {
	Coordinator string `yaml:"coordinator"`
	Fingerprint string `yaml:"fingerprint,omitempty"` // empty: a certificate the system trusts
	// Only is whose jobs this computer takes, the one place that says it. Missing:
	// everybody's. It is written before the token: a file that was cut before the end
	// of the list has no token, and is not valid.
	Only  []string `yaml:"only,omitempty"`
	Token string   `yaml:"token"`
	Code  string   `yaml:"code,omitempty"` // SHA-256 of the code it joined with
}

// loadAgentConfig reads the file. An empty list is an error: taken for none, it
// would open a computer that somebody meant to keep. A list comes with an error too,
// if only the rest is wrong.
func loadAgentConfig(path string) (agentConfig, error) {
	missing := []string{""}
	cfg := agentConfig{Only: missing}
	if err := readYAML(path, &cfg); err != nil {
		return agentConfig{}, err
	}
	var err error
	if len(cfg.Only) > 0 && &cfg.Only[0] == &missing[0] {
		cfg.Only = nil
	} else if cfg.Only, err = tlsid.ParseOnly(strings.Join(cfg.Only, ",")); err != nil {
		return agentConfig{}, fmt.Errorf("%s: only: it must be a list such as [ana, bob]: %w; without that line the computer takes the jobs of everybody", path, err)
	}
	if cfg.Coordinator, err = checkConnection(cfg.Coordinator, cfg.Fingerprint, cfg.Token); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// nodeConfig is the configuration of this machine as a node.
func (a *App) nodeConfig() (agentConfig, error) {
	cfg, err := loadAgentConfig(a.agentConfigPath())
	if errors.Is(err, fs.ErrNotExist) {
		err = errors.New("this machine is not a node yet: \"stormo node enroll <name>\" on a client prints the string for \"stormo agent --join -\" here")
	}
	return cfg, err
}

// secretsDir holds the secrets of each project in <project>.env, for the jobs
// that run on this machine, as a node or not.
func (a *App) secretsDir() string { return filepath.Join(a.Home, "secrets") }

// oldSecrets refuses the file whose secrets went to the jobs of every project.
func (a *App) oldSecrets() error {
	old := filepath.Join(a.Home, "agent", "secrets.env")
	if _, err := os.Lstat(old); err != nil {
		return nil //nolint:nilerr // there is none
	}
	return fmt.Errorf("%s is not used any more: move its lines to %s, one file for each project, mode 600; "+
		"a job gets only what it names in \"secrets\"", old, filepath.Join(a.secretsDir(), "<project>.env"))
}

// keepFolders is how long the folders of a project stay with no job using them.
const keepFolders = 30 * 24 * time.Hour

type agentFlags struct {
	join, pathExtra string
	only            []string // with join
	maxJobs         int
	limits          model.NodeLimits
	keepFolders     time.Duration
}

func (a *App) agentFlags(name string) (*flag.FlagSet, *agentFlags) {
	fl, f := flags(name), &agentFlags{keepFolders: keepFolders}
	fl.Var(&heardFlag{set: func(s string) (err error) {
		if s == "0" {
			f.keepFolders = 0
			return nil
		}
		if f.keepFolders, err = parseDuration(s); err != nil {
			return fmt.Errorf("%w, nor 0 to keep them for ever", err)
		}
		return nil
	}}, "keep-folders", "")
	fl.StringVar(&f.join, "join", "", "")
	fl.IntVar(&f.maxJobs, "max-jobs", 0, "")
	fl.StringVar(&f.pathExtra, "path-extra", "", "")
	number := func(name string, most float64, set func(float64) error) {
		fl.Var(&heardFlag{set: func(s string) error {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil || !(v >= 0 && v <= most) { // also refuses NaN
				return fmt.Errorf("not a number from 0 to %.0f", most)
			}
			return set(v)
		}}, name, "")
	}
	number("min-free-disk", 1<<20, func(v float64) error { b := uint64(v * (1 << 30)); f.limits.MinDiskFree = &b; return nil })
	number("max-load", 1000, func(v float64) error {
		if v == 0 {
			return errors.New("with 0 no heavy job would ever come; for no limit: --max-load 1000")
		}
		f.limits.MaxLoad = &v
		return nil
	})
	number("min-free-memory", 100, func(v float64) error { v /= 100; f.limits.MinMemoryFree = &v; return nil })
	fl.Var(onlyFlag(&f.only), "only", "")
	fl.StringVar(&f.limits.Power, "power", model.PowerWarn, "")
	return fl, f
}

func (f *agentFlags) check() error {
	if f.maxJobs < 0 {
		return errors.New("--max-jobs must not be negative")
	}
	if len(f.only) > 0 && f.join == "" {
		return fmt.Errorf("--only goes with --join. A computer that is a node already keeps the choice in a file, for every start: "+
			"stormo agent only %s", strings.Join(f.only, ","))
	}
	if p := f.limits.Power; p != model.PowerIgnore && p != model.PowerWarn && p != model.PowerRequire {
		return fmt.Errorf("--power %q: it must be ignore, warn or require", p)
	}
	return nil
}

func (a *App) agent(ctx context.Context, name string, args []string) int {
	base := filepath.Join(a.Home, "agent")
	fl, f := a.agentFlags(name)
	if _, code, done := a.parse(fl, args, 0); done {
		return code
	}
	if err := f.check(); err != nil {
		return a.wrongUsage(err.Error(), help(name))
	}
	a.keepLogSmall(ctx)
	if err := a.oldSecrets(); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	var cfg agentConfig
	var err error
	if f.join != "" {
		// Last of the checks: it uses the code up.
		if cfg, err = a.join(ctx, base, f.join, f.only); err != nil {
			code := model.ExitConfig
			if r := (*refusal)(nil); errors.As(err, &r) {
				code = r.code
			}
			return a.fail(code, err)
		}
	} else if cfg, err = a.nodeConfig(); err != nil {
		return a.fail(model.ExitConfig, err)
	}
	// Set once, so that detection and every job see the same tools.
	if f.pathExtra != "" {
		if err := os.Setenv("PATH", f.pathExtra+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
			return a.fail(model.ExitConfig, err)
		}
	}
	a.notice("agent started for %s", cfg.Coordinator)
	a.notice("%s", whoseJobs(cfg.Only))
	var asking sync.WaitGroup
	defer asking.Wait()
	known, stopAsking := context.WithCancel(ctx)
	defer stopAsking()
	asking.Go(func() { a.warnOnceKnown(known) })
	f.limits.Only = cfg.Only
	book := a.nodeAddresses(cfg)
	err = agent.Run(ctx, agent.Config{
		Home:   a.Home,
		Others: book.list, Told: book.learn,
		Only: func() ([]string, error) { cfg, err := a.nodeConfig(); return cfg.Only, err },
		URL:  cfg.Coordinator, Fingerprint: cfg.Fingerprint, Token: cfg.Token, MaxJobs: f.maxJobs, Limits: f.limits, SecretsDir: a.secretsDir(), Hide: a.ownSecrets, KeepFolders: f.keepFolders,
		WorkRoot: filepath.Join(base, "work"), SpoolDir: filepath.Join(base, "spool"),
		Detect: a.detect, Version: a.release(), Log: slog.New(slog.NewTextHandler(a.Stderr, nil)),
	})
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	a.notice("agent stopped")
	return model.ExitOK
}
