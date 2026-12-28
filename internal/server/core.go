// Package server is the coordinator: it accepts jobs and code, gives jobs to
// nodes by lease and keeps their logs and artifacts.
//
// Core holds all of its behaviour; Handler exposes it over HTTP.
package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/report"
	"github.com/lorexoff/stormo/internal/sched"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/store"
	"github.com/lorexoff/stormo/internal/tlsid"
)

const (
	tickEvery  = 5 * time.Second
	pruneEvery = time.Hour

	snapshotRetention = 7 * 24 * time.Hour   // after the last job that used it ended
	minSnapshotAge    = 24 * time.Hour       // since it was uploaded or confirmed
	logRetention      = 30 * 24 * time.Hour  // logs and artifacts, after the attempt ended
	historyRetention  = 180 * 24 * time.Hour // finished jobs and their attempts
	auditRetention    = 365 * 24 * time.Hour

	codeValidity = 15 * time.Minute

	// Of a job, in JSON, without the tests to repeat: every pass of the scheduler
	// loads the whole queue.
	maxJob = 64 << 10
)

var (
	errClosed = errors.New("the coordinator is shutting down")
	errCode   = errors.New("this code is wrong, expired or already used: get another access string with \"stormo node enroll <name>\"")
)

// Refusal is a request the coordinator does not accept as it is. ExitCode is
// one of the model's exit codes and says who has to act.
type Refusal struct {
	ExitCode int
	Reason   string
}

func (r *Refusal) Error() string { return r.Reason }

func refuse(exitCode int, format string, args ...any) error {
	return &Refusal{exitCode, fmt.Sprintf(format, args...)}
}

// Config configures a coordinator. Only DataDir is required. APIToken is that of
// the access "local", which is an admin.
type Config struct {
	DataDir, APIToken string
	Version           string // of the program, told in the status

	Now    store.Clock  // default time.Now
	Limits sched.Limits // default sched.DefaultLimits
	Log    *slog.Logger // default slog.Default

	// How long what is over is kept: the code of a job after it ended (default 7
	// days), its log and artifacts (30) and the job itself (180).
	KeepSnapshots, KeepFiles, KeepHistory time.Duration

	Unsynced bool // tests only: store.OpenUnsynced
}

// Core is the coordinator without HTTP. Every decision about time follows
// Config.Now, and nothing happens in the background unless Run is active.
type Core struct {
	cfg     Config
	log     *slog.Logger
	store   *store.Store
	archive *archive.Archive
	unlock  func()

	wake  chan struct{} // holds one event until the scheduler looks
	pass  sync.Mutex    // held during a scheduling pass
	turns sched.Turns   // whose job goes first, guarded by pass
	done  chan struct{} // closed by Close
	busy  sync.WaitGroup

	mu      sync.Mutex // guards what follows, never held during I/O
	closed  bool
	waiting map[string]*request // node id -> its open request for work
	reasons map[string]string   // job id -> why it is waiting, as of the last pass
	asking  []model.Job         // the queued jobs that need commands, as of the last pass
	askers  int                 // the persons in asking: its first jobs are one of each
	asked   map[string]int      // node id -> how many questions with several persons
	uploads map[string]*usage   // lease -> what it stores, while uploads run
	// Registrations that stopped being valid: how many so far, and the last one
	// of each node and, by accessKey, of each access.
	revocations uint64
	revoked     map[string]uint64
	// Joins refused since the log last told about them, and when that was.
	refusedJoins int
	refusalsTold time.Time

	visits   map[*visit]struct{} // the open requests of clients
	requests map[string]int      // how many are open, by accessKey or node id
	// The places for the manifests that are held in memory, by access, and those for
	// large ones. None is ever taken out: they are as many as the names of accesses,
	// which are never given twice.
	manifests map[string]chan struct{}
	// Noted and not written yet: when each access was last used, the requests
	// refused and whose they were. Then when each was last written.
	used         map[string]time.Time
	refused      int
	refusedBy    string
	usedNoted    map[string]time.Time
	refusedNoted time.Time

	passed time.Time // when the assignment loop last did its pass
	sizes  map[string]int64

	localValid bool
	public     tlsid.Access           // how others reach this coordinator, without a secret
	told       atomic.Pointer[string] // the addresses that answers give, with commas

	// Changed by tests only.
	readyWithin   time.Duration
	pollWait      time.Duration
	artifactQuota int64
	maxStream     int64 // bytes of contents in a stream to a node
	artifactFiles int
	writeAt       func(*os.File, []byte, int64) (int, error)
	strangerWait  time.Duration
	bodyWait      time.Duration
	maxOpen       int
	largeManifest int64 // bytes
	diskFree      func(path string) (uint64, error)
}

// NewCore opens the data directory, which belongs to one coordinator at a time.
func NewCore(cfg Config) (*Core, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Limits == (sched.Limits{}) {
		cfg.Limits = sched.DefaultLimits()
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	cfg.KeepSnapshots = cmp.Or(cfg.KeepSnapshots, snapshotRetention)
	cfg.KeepFiles = cmp.Or(cfg.KeepFiles, logRetention)
	cfg.KeepHistory = cmp.Or(cfg.KeepHistory, historyRetention)
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "leases"), 0o700); err != nil {
		return nil, err
	}
	unlock, err := platform.TryLock(filepath.Join(cfg.DataDir, "lock"))
	if errors.Is(err, platform.ErrLocked) {
		return nil, fmt.Errorf("another coordinator is using %s", cfg.DataDir)
	}
	if err != nil {
		return nil, err
	}
	a, err := archive.Open(filepath.Join(cfg.DataDir, "archive"), cfg.Now)
	if err != nil {
		unlock()
		return nil, err
	}
	open := store.Open
	if cfg.Unsynced {
		open = store.OpenUnsynced
	}
	s, err := open(filepath.Join(cfg.DataDir, "stormo.db"), cfg.Now)
	if err != nil {
		unlock()
		return nil, err
	}
	c := &Core{
		cfg: cfg, log: cfg.Log, store: s, archive: a, unlock: unlock,
		wake: make(chan struct{}, 1), done: make(chan struct{}),
		waiting: map[string]*request{}, reasons: map[string]string{}, uploads: map[string]*usage{}, revoked: map[string]uint64{},
		readyWithin: 3 * tickEvery, pollWait: defaultPollWait, artifactQuota: defaultArtifactQuota, maxStream: api.MaxStream, artifactFiles: defaultArtifactFiles,
		writeAt: (*os.File).WriteAt, strangerWait: joinLimit, bodyWait: defaultBodyWait, maxOpen: defaultMaxOpen, largeManifest: defaultLargeManifest, diskFree: platform.DiskFree,
		visits: map[*visit]struct{}{}, requests: map[string]int{}, manifests: map[string]chan struct{}{}, used: map[string]time.Time{}, usedNoted: map[string]time.Time{},
	}
	if cfg.APIToken != "" {
		if c.localValid, err = s.SetLocal(context.Background(), hash([]byte(cfg.APIToken))); err != nil {
			return nil, errors.Join(err, c.Close())
		}
	}
	return c, nil
}

// Close ends Run and every open Poll, waits for them and releases the data
// directory. Stop serving HTTP first: other calls must be over.
func (c *Core) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.done)
	c.mu.Unlock()
	c.busy.Wait()
	err := errors.Join(c.noteAccesses(context.Background(), true), c.store.Close())
	c.unlock()
	return err
}

// begin registers a call that Close must wait for; busy.Done ends it.
func (c *Core) begin() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errClosed
	}
	c.busy.Add(1)
	return nil
}

// signal has the scheduler look at the queue. One pending signal is enough:
// the pass it starts sees everything stored before.
func (c *Core) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Run schedules on events, sweeps every 5 s and prunes hourly, until ctx ends
// or the Core is closed.
func (c *Core) Run(ctx context.Context) error {
	if err := c.begin(); err != nil {
		return err
	}
	defer c.busy.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var pruner sync.WaitGroup
	defer pruner.Wait()
	defer cancel()
	pruner.Go(func() { // apart, because it can take long
		c.repeat(ctx, pruneEvery, nil, "prune", func(ctx context.Context) error {
			return errors.Join(c.retain(ctx), c.measure(ctx))
		})
	})
	c.repeat(ctx, tickEvery, c.wake, "schedule", func(ctx context.Context) error {
		err := c.Tick(ctx)
		if err == nil {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.passed = time.Now() // monotonic: it says how long ago, not when
		}
		return err
	})
	return nil
}

// repeat calls tick now and at every interval, and Dispatch at every event.
func (c *Core) repeat(ctx context.Context, every time.Duration, events <-chan struct{}, what string, tick func(context.Context) error) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	next := tick
	for {
		if err := next(ctx); err != nil && ctx.Err() == nil {
			c.log.Error(what, "err", err)
		}
		select {
		case <-ticker.C:
			next = tick
		case <-events:
			next = c.Dispatch
		case <-ctx.Done():
			return
		case <-c.done:
			return
		}
	}
}

// PutSnapshot stores a manifest and says which contents are still missing.
func (c *Core) PutSnapshot(m snapshot.Manifest) (api.SnapshotResponse, error) {
	id, missing, err := c.archive.PutManifest(m)
	if err != nil {
		return api.SnapshotResponse{}, err
	}
	return api.SnapshotResponse{ID: id, Missing: append([]string{}, missing...)}, nil
}

// PutBlob stores a content under its hash, while there is room.
func (c *Core) PutBlob(sha string, r io.Reader) error {
	return c.archive.PutBlob(sha, c.whileRoom(r, minFree))
}

// needRoom refuses what would leave less than some space free on the disk. Results
// are always taken: a job that is over must not be lost.
func (c *Core) needRoom(least uint64) error {
	free, err := c.diskFree(c.cfg.DataDir)
	if err != nil || free >= least { // not known: go on
		return nil
	}
	return fmt.Errorf("%w: it has %.1f GiB free, and this needs %g: whoever runs it has to free some",
		errNoRoom, float64(free)/(1<<30), float64(least)/(1<<30))
}

// whileRoom reads r and looks at the disk before the first byte and at each MiB.
func (c *Core) whileRoom(r io.Reader, least uint64) io.Reader {
	return &roomReader{c: c, r: r, least: least}
}

type roomReader struct {
	c     *Core
	r     io.Reader
	least uint64
	left  int // bytes until the next look
}

func (r *roomReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		if err := r.c.needRoom(r.least); err != nil {
			return 0, err
		}
		r.left = 1 << 20
	}
	n, err := r.r.Read(p)
	r.left -= n
	return n, err
}

// mayRead lets a node read the snapshots of its jobs. To the others it says what
// is said of one that does not exist.
func (c *Core) mayRead(ctx context.Context, node, id string) error {
	ok, err := c.store.HasJobOn(ctx, node, id)
	if err == nil && !ok {
		err = fmt.Errorf("manifest %s: %w", id, archive.ErrNotFound)
	}
	return err
}

// snapshotOf opens the manifest of a snapshot for a node that has a job on it.
func (c *Core) snapshotOf(ctx context.Context, node, id string) (io.ReadCloser, error) {
	if err := c.mayRead(ctx, node, id); err != nil {
		return nil, err
	}
	return c.archive.Manifest(id)
}

// checkContents refuses contents that are not in the snapshot, all together.
func (c *Core) checkContents(ctx context.Context, node string, r api.ContentsRequest) error {
	if err := c.mayRead(ctx, node, r.Snapshot); err != nil {
		return err
	}
	left := make(map[string]bool, len(r.SHA256))
	for _, sha := range r.SHA256 {
		left[sha] = true
	}
	for e, err := range c.archive.Entries(r.Snapshot) {
		if err != nil {
			return err
		}
		if e.Link == "" {
			delete(left, e.SHA256)
		}
		if len(left) == 0 {
			break
		}
	}
	for _, sha := range r.SHA256 {
		if left[sha] {
			return fmt.Errorf("blob %s: %w", sha, archive.ErrNotFound)
		}
	}
	return nil
}

// Submit adds a job, or returns the one a repeated submission had added. What
// cannot run is refused with a Refusal.
func (c *Core) Submit(ctx context.Context, submitter string, r api.SubmitRequest) (api.SubmitResponse, error) {
	var none api.SubmitResponse
	if err := validate(r); err != nil {
		return none, err
	}
	key, err := contentKey(r)
	if err != nil {
		return none, err
	}
	job := store.NewJob{
		Project: r.Project, Name: r.Name, SnapshotID: r.SnapshotID, Key: key, IdempotencyKey: r.IdempotencyKey,
		Submitter: submitter, Source: r.Source, Setup: r.Setup, ForcedNode: r.ForcedNode, Spec: r.Spec, Fresh: r.Fresh,
		Commit: r.Commit, Dirty: r.Dirty, Only: r.Only,
	}
	// Before any refusal: the job may be there although its node is gone.
	id, err := c.store.Existing(ctx, job)
	if err == nil {
		return api.SubmitResponse{ID: id, Existed: true}, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return none, err
	}
	if err := c.needRoom(minFree); err != nil {
		return none, err
	}
	missing, err := c.archive.Touch(r.SnapshotID)
	if errors.Is(err, archive.ErrNotFound) {
		return none, refuse(model.ExitInfra, "snapshot %s is not uploaded", r.SnapshotID)
	}
	if err != nil {
		return none, err
	}
	if n := len(missing); n > 0 {
		more := ""
		if n == archive.MaxMissing {
			more = "at least "
		}
		return none, refuse(model.ExitInfra, "snapshot %s is incomplete: %s%d file(s) to upload", r.SnapshotID, more, n)
	}
	nodes, err := c.store.Nodes(ctx)
	if err != nil {
		return none, err
	}
	d := sched.Choose(model.Job{Project: r.Project, Submitter: submitter, ForcedNode: r.ForcedNode, Spec: r.Spec}, nodes,
		func(string) bool { return false }, c.cfg.Now(), c.cfg.Limits)
	if d.Verdict == sched.Reject {
		return none, refuse(model.ExitNoNode, "%s", d.Reason)
	}
	id, existed, err := c.store.Enqueue(ctx, job)
	if errors.Is(err, store.ErrTooMany) {
		return none, refuse(model.ExitInfra, "access %s has %d jobs that are not over, which is the most: "+
			"wait until some are, or end those you do not need with \"stormo cancel <id>\"", submitter, store.MaxUnfinished)
	}
	if err != nil {
		return none, err
	}
	c.signal()
	return api.SubmitResponse{ID: id, Existed: existed}, nil
}

// validate checks again what the CLI has checked. The services file and the
// project tree are not here, so the services a job needs count as declared.
func validate(r api.SubmitRequest) error {
	if !snapshot.ValidHash(r.SnapshotID) {
		return refuse(model.ExitConfig, "snapshot id is not a SHA-256: %q", r.SnapshotID)
	}
	p := config.Project{Name: r.Project, SetupSecrets: r.Spec.ProjectSetupSecrets, Jobs: map[string]config.Job{r.Name: r.Spec}}
	// The null device stands for a tree without packages.
	if errs := config.Validate(&p, &config.Services{Names: r.Spec.Needs.Services}, os.DevNull); len(errs) > 0 {
		return refuse(model.ExitConfig, "%v", errors.Join(errs...))
	}
	for what, id := range map[string]string{"source": r.Source, "idempotency key": r.IdempotencyKey} {
		if id != "" && !randomID.MatchString(id) {
			return refuse(model.ExitConfig, "invalid %s: it must be 32 hexadecimal digits", what)
		}
	}
	// The tests to repeat have a limit of their own, below.
	rest := r
	rest.Only = nil
	if b, err := json.Marshal(rest); err != nil {
		return err
	} else if len(b) > maxJob {
		return refuse(model.ExitConfig, "job %s is too large: its commands, variables and lists take %d KiB, and %d is the most: "+
			"move long scripts into files of the project", r.Name, (len(b)+1023)>>10, maxJob>>10)
	}
	if r.Commit != "" && !commitID.MatchString(r.Commit) {
		return refuse(model.ExitConfig, "invalid commit %q", r.Commit)
	}
	if len(r.Only) == 0 {
		return nil
	}
	if r.Spec.Suite == nil {
		return refuse(model.ExitConfig, "only a job with a suite can repeat some of its tests")
	}
	asked := model.Outcome{Tests: &model.Tests{Failures: r.Only}}
	asked.Bound()
	if !slices.Equal(asked.Tests.Failures, r.Only) {
		return refuse(model.ExitConfig, "invalid list of tests to repeat")
	}
	if r.Spec.Suite.Type == config.SuiteJUnit {
		if _, _, err := report.Rerun(r.Spec.Suite, r.Spec.Cwd, r.Only); err != nil {
			return refuse(model.ExitConfig, "%v", err)
		}
	}
	return nil
}

var (
	commitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	randomID = regexp.MustCompile(`^[0-9a-f]{32}$`) // of the commands since 0.1.0
)

// contentKey is equal for requests that would run the same thing.
func contentKey(r api.SubmitRequest) (string, error) {
	b, err := json.Marshal([]any{r.Project, r.Name, r.SnapshotID, r.Setup, r.ForcedNode, r.Spec, r.Only})
	return hash(b), err
}

func hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Job returns a job with its attempts and the current reason it is waiting.
func (c *Core) Job(ctx context.Context, id string) (api.JobView, error) {
	j, err := c.store.Job(ctx, id)
	if err != nil {
		return api.JobView{}, fmt.Errorf("job %q: %w", id, err)
	}
	attempts, err := c.store.Attempts(ctx, id)
	if err != nil {
		return api.JobView{}, err
	}
	comparison, err := c.compare(ctx, &j)
	if err != nil {
		return api.JobView{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if reason, ok := c.reasons[id]; ok && j.State == model.JobQueued {
		j.WaitReason = reason
	}
	return api.JobView{Job: j, Attempts: append([]model.Attempt{}, attempts...), Comparison: comparison}, nil
}

// LastRun returns the last run of a job from a folder that has a result of its
// tests.
func (c *Core) LastRun(ctx context.Context, submitter, project, name, source string) (model.Job, error) {
	j, err := c.store.LastRun(ctx, submitter, project, name, source)
	if err != nil {
		return j, fmt.Errorf("finished run of job %q: %w", name, err)
	}
	return j, nil
}

// Status lists the nodes and counts the unfinished jobs. The names of the secrets
// and of the commands are left out: no project has to know those of the others.
func (c *Core) Status(ctx context.Context) (api.Status, error) {
	nodes, err := c.store.Nodes(ctx)
	if err != nil {
		return api.Status{}, err
	}
	// Only an admin may list the accesses: the others learn no more than which
	// names of a node's list have none.
	var accesses []model.Access
	if slices.ContainsFunc(nodes, func(n model.Node) bool { return len(n.Info.Limits.Only) > 0 }) {
		if accesses, err = c.store.Accesses(ctx); err != nil {
			return api.Status{}, err
		}
	}
	for i := range nodes {
		// Stored by an earlier version, a node can have sent anything.
		h := api.HeartbeatRequest{Info: nodes[i].Info, Projects: nodes[i].Projects}
		h.Bound()
		nodes[i].Info, nodes[i].Projects = h.Info, h.Projects
		nodes[i].Info.Secrets, nodes[i].Info.Commands = nil, nil
		nodes[i].NoAccess = store.Unused(nodes[i].Info.Limits.Only, accesses)
	}
	// One computer has nothing to be compared with. The status does not fail for this.
	if len(nodes) > 1 {
		runs, err := c.store.CleanRuns(ctx)
		if err != nil {
			c.log.Error("speed of the nodes", "err", err)
		}
		speeds := sched.Speeds(runs)
		for i := range nodes {
			if s, ok := speeds[nodes[i].ID]; ok {
				nodes[i].Speed = &model.NodeSpeed{Times: s.Times, Than: s.Than, Runs: s.Runs}
			}
		}
	}
	queued, running, err := c.store.Counts(ctx)
	if err != nil {
		return api.Status{}, err
	}
	active, err := c.store.Unfinished(ctx, api.MaxActive)
	jobs := make([]api.ActiveJob, len(active))
	for i, j := range active {
		jobs[i] = api.ActiveJob{ID: j.ID, Submitter: j.Submitter, Project: j.Project, Name: j.Name, State: j.State,
			Wait: j.Wait, WaitReason: j.WaitReason}
		if j.State == model.JobRunning { // a queued one can have the node it was lost on
			jobs[i].NodeID = j.NodeID
		}
	}
	// The reason of this moment is in memory: the database has that of when the
	// waiting began.
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range jobs {
		if reason, ok := c.reasons[jobs[i].ID]; ok && jobs[i].State == model.JobQueued {
			jobs[i].WaitReason = reason
		}
	}
	return api.Status{Version: c.cfg.Version, Nodes: append([]model.Node{}, nodes...), Queued: queued, Running: running, Jobs: jobs}, err
}

// Cancel ends a job. Its node learns at the next heartbeat.
func (c *Core) Cancel(ctx context.Context, jobID string) error {
	if err := c.store.Cancel(ctx, jobID); err != nil {
		return fmt.Errorf("job %q: %w", jobID, err)
	}
	c.signal()
	return nil
}

// AddNode registers a node and returns its token, of which only the hash is
// kept. With replace, a node with that name keeps everything but its token.
//
// Only tests call it: the program enrolls a node, which then joins with a code.
func (c *Core) AddNode(ctx context.Context, id string, replace bool) (string, error) {
	if !config.ValidName(id) {
		return "", refuse(model.ExitConfig, "invalid node name %q", id)
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := hex.EncodeToString(b)
	if err := c.store.AddNode(ctx, id, hash([]byte(token)), replace); err != nil {
		return "", fmt.Errorf("node %s: %w", id, err)
	}
	if replace {
		c.revoke(id)
	}
	c.log.Info("node added", "node", id, "replace", replace)
	return token, nil
}

// Announce sets the address and the fingerprint that access strings give to
// nodes, with the other addresses of --url. Call it before the Handler gets requests.
func (c *Core) Announce(host, fingerprint string, also ...string) {
	c.public = tlsid.Access{Host: host, Fingerprint: fingerprint, Also: strings.Join(also, ",")}
}

// Tell sets the addresses that answers give to clients and nodes. It can be called
// at any time.
func (c *Core) Tell(addresses []string) {
	told := strings.Join(tlsid.Tellable(addresses), ",")
	c.told.Store(&told)
}

// Enroll returns what a new node needs to join, of which only a hash is kept.
// With replace, a node with that name keeps everything but its token, and keeps
// that too until the code is used.
func (c *Core) Enroll(ctx context.Context, id string, replace bool) (tlsid.Access, error) {
	if !config.ValidName(id) {
		return tlsid.Access{}, refuse(model.ExitConfig, "invalid node name %q", id)
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b) // it never fails
	a := c.public
	a.Node, a.Secret = id, hex.EncodeToString(b)
	if err := c.store.AddCode(ctx, hash([]byte(a.Secret)), id, replace, codeValidity); err != nil {
		return tlsid.Access{}, fmt.Errorf("node %s: %w", id, err)
	}
	c.log.Info("join code created", "node", id, "replace", replace)
	return a, nil
}

// Join registers the node that a code was made for with the hash of its token.
// Failures are not limited: a code cannot be guessed, and a limit would let
// anybody keep the nodes out.
func (c *Core) Join(ctx context.Context, code, tokenHash string) error {
	if !snapshot.ValidHash(tokenHash) {
		return refuse(model.ExitConfig, "the hash of the token is not a SHA-256")
	}
	node, changed, err := c.store.UseCode(ctx, hash([]byte(code)), tokenHash)
	if errors.Is(err, store.ErrNotFound) {
		c.logRefusedJoins(1)
		return errCode
	}
	if err != nil {
		return fmt.Errorf("node %s: %w", node, err)
	}
	if changed {
		c.revoke(node)
		c.log.Info("node joined", "node", node)
	}
	return nil
}

// logRefusedJoins counts refused joins and tells about them once a minute at
// most, so that nobody can fill the log.
func (c *Core) logRefusedJoins(more int) {
	now := c.cfg.Now()
	c.mu.Lock()
	c.refusedJoins += more
	n := c.refusedJoins
	due := n > 0 && now.Sub(c.refusalsTold).Abs() >= time.Minute
	if due {
		c.refusedJoins, c.refusalsTold = 0, now
	}
	c.mu.Unlock()
	if due {
		c.log.Warn("join refused: the code is wrong, expired or used", "refused", n)
	}
}

// SetDrained stops or resumes giving new jobs to a node.
func (c *Core) SetDrained(ctx context.Context, id string, drained bool) error {
	if err := c.store.SetDrained(ctx, id, drained); err != nil {
		return fmt.Errorf("node %q: %w", id, err)
	}
	c.signal()
	return nil
}

// ResumeNode gives new jobs to a drained node again, and says whose.
func (c *Core) ResumeNode(ctx context.Context, id string) (api.ResumeResponse, error) {
	r, err := c.store.Resume(ctx, id)
	if err != nil {
		return api.ResumeResponse{}, fmt.Errorf("node %q: %w", id, err)
	}
	c.signal()
	return api.ResumeResponse{Drained: r.Drained, Seen: r.Seen, Only: r.Only}, nil
}

// RemoveNode forgets a node and releases its jobs.
func (c *Core) RemoveNode(ctx context.Context, id string) error {
	if err := c.store.RemoveNode(ctx, id); err != nil {
		return fmt.Errorf("node %q: %w", id, err)
	}
	c.revoke(id)
	c.signal()
	c.log.Info("node removed", "node", id)
	return nil
}

// Confirm starts an assigned job: the node runs nothing before it succeeds.
func (c *Core) Confirm(ctx context.Context, nodeID, lease string) error {
	return c.store.Confirm(ctx, nodeID, lease)
}

// Heartbeat records a node's state, renews the leases it holds and returns
// those it must stop.
//
// Only tests call it: the handler knows the token of the request too.
func (c *Core) Heartbeat(ctx context.Context, nodeID string, r api.HeartbeatRequest) (api.HeartbeatResponse, error) {
	return c.heartbeat(ctx, caller{node: nodeID}, r)
}

func (c *Core) heartbeat(ctx context.Context, who caller, r api.HeartbeatRequest) (api.HeartbeatResponse, error) {
	r.Bound() // the only way in for what a node says about itself
	stop, err := c.store.Heartbeat(ctx, who.node, r.Info, r.Projects, r.Held, who.tokenHash)
	if errors.Is(err, store.ErrNotFound) && who.tokenHash != "" {
		err = errRevoked // replaced or removed since it was checked
	}
	if err != nil {
		return api.HeartbeatResponse{}, err
	}
	c.signal()
	return api.HeartbeatResponse{Stop: stop, Only: r.Info.Limits.Only, Look: c.look(who.node, r.Info)}, nil
}

// look returns the commands to ask a node about, in the order of asking. It goes by
// what the node has just said of itself, not by what it was at the last pass. Each
// time another person is the first: a node forgets old answers when there are too
// many, and the same ones would always be asked again before those of the last.
func (c *Core) look(nodeID string, info model.NodeInfo) []string {
	c.mu.Lock()
	jobs, people, first := c.asking, c.askers, 0 // jobs is replaced as a whole, never changed
	if people > 1 {
		if c.asked == nil {
			c.asked = map[string]int{}
		}
		first = c.asked[nodeID] % people
		c.asked[nodeID]++
	}
	c.mu.Unlock()
	var names []string
	for i := range jobs {
		j := jobs[i]
		if i < people {
			j = jobs[(i+first)%people]
		}
		for _, name := range sched.Unanswered(j, nodeID, info) {
			if len(names) == config.MaxCommands {
				return names
			}
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// Complete records the result of an attempt. Delivering it again is fine.
func (c *Core) Complete(ctx context.Context, nodeID, lease string, o model.Outcome) error {
	o.Bound() // the node has done it, if it is an honest one
	if err := c.store.Complete(ctx, nodeID, lease, o); err != nil {
		return err
	}
	c.signal()
	return nil
}
