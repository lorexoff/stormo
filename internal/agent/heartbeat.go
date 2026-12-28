package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/services"
	"github.com/lorexoff/stormo/internal/workspace"
)

const (
	detectEvery        = time.Hour
	detectUnknownEvery = time.Minute // at first, while something is unknown
	pruneEvery         = 10 * time.Minute
	pruneLimit         = time.Minute
)

// heartbeats sends what is known, one at a time. It waits for nothing but the
// first information and its own requests.
func (a *agent) heartbeats(ctx context.Context) {
	if !wait(ctx, a.ready) {
		return
	}
	var refusals backoff
	var refusedAt time.Time // the first 401 since any other answer
	told := false
	for {
		began := time.Now()
		heard, err := a.beat(ctx)
		pause := a.cfg.HeartbeatEvery - time.Since(began)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.logFailure("heartbeat", "", err)
		} else {
			if !heard && !told { // once, not at every heartbeat
				a.log.Error("the coordinator does not know that this node takes the jobs of some accesses only, " +
					"so the node asks for no work: update the coordinator first")
			}
			told = !heard
		}
		// Other errors keep the pace: a wait of 60 s is longer than a lease.
		if s := status(err); s == http.StatusUnauthorized || s == http.StatusUpgradeRequired {
			pause = max(pause, refusals.next())
		} else {
			refusals = backoff{}
		}
		switch s := status(err); {
		case s == http.StatusUnauthorized:
			if refusedAt.IsZero() {
				refusedAt = time.Now()
			}
			// A monotonic clock, which stands still while the machine sleeps.
			if left := model.LeasePeriod - time.Since(refusedAt); left > 0 {
				pause = min(pause, left)
			} else {
				a.setRefused(true)
			}
		case err == nil:
			refusedAt = time.Time{}
			a.setRefused(false)
		case s != 0:
			refusedAt = time.Time{}
		}
		if !a.untilFound(ctx, pause, err == nil) {
			return
		}
	}
}

// setRefused stops the jobs of a node whose token is no longer valid. It was
// removed or replaced and never hears which jobs to stop, while others may be
// running them again. Finished results stay for a start with a new token.
func (a *agent) setRefused(refused bool) {
	a.mu.Lock()
	changed := a.refused != refused
	a.refused = refused
	for _, at := range a.attempts {
		if refused && at.running {
			at.stop()
		}
	}
	a.mu.Unlock()
	switch {
	case changed && refused:
		a.log.Error("the coordinator refuses this node's token: its jobs are stopped and it asks for no more. " +
			"If the node was removed or enrolled again, give the string of \"stormo node enroll\" to \"stormo agent --join -\" here")
	case changed:
		a.log.Info("the coordinator accepts this node again")
		a.wakePolls()
	}
}

// beat sends one heartbeat. It returns false if the coordinator answered without
// the list of this node.
func (a *agent) beat(ctx context.Context) (listed bool, err error) {
	req := api.HeartbeatRequest{Held: []string{}}
	a.mu.Lock()
	req.Info, req.Projects = a.info, a.projects // replaced as a whole, never changed
	req.Info.Commands = a.commands
	for lease, at := range a.attempts {
		if !at.lost {
			req.Held = append(req.Held, lease)
		}
	}
	a.mu.Unlock()
	req.Info.Version = a.cfg.Version // never the one saved before an update
	slices.Sort(req.Held)
	body, err := json.Marshal(req)
	if err != nil {
		return false, err
	}
	var res api.HeartbeatResponse
	if err := a.call(ctx, beatLimit, "POST", "/v1/agent/heartbeat", body, &res); err != nil {
		return false, err
	}
	a.mu.Lock()
	a.echo = res.Only // compared with the list of that moment, not with the one sent
	a.state.Heartbeat = time.Now()
	a.mu.Unlock()
	a.tell()
	a.wakePolls()
	a.lookFor(res.Look)
	for _, lease := range res.Stop {
		a.lose(lease)
	}
	return slices.Equal(res.Only, req.Info.Limits.Only), nil
}

// detection keeps the information of the node up to date.
func (a *agent) detection(ctx context.Context) {
	var due time.Time
	var pending []string // what was unknown last time
	var pause time.Duration
	a.mu.Lock()
	info := a.info
	a.mu.Unlock()
	if known(info) { // saved by an earlier run; a detection takes long
		if info = a.cfg.Refresh(ctx, info); ctx.Err() != nil {
			return
		}
		a.setInfo(info)
	}
	for {
		if !time.Now().Before(due) {
			found := a.cfg.Detect(ctx)
			if ctx.Err() != nil {
				return // what an interrupted detection did not find may be there
			}
			due = time.Now().Add(detectUnknownEvery)
			if known(found) {
				info = keepKnown(info, found)
				// What stays unknown may never be known: ask less and less.
				switch now := unknowns(info); {
				case len(now) == 0:
					pending, pause = nil, detectEvery
				case slices.Equal(now, pending):
					pause = min(2*pause, detectEvery)
				default:
					pending, pause = now, detectUnknownEvery
				}
				due = time.Now().Add(pause)
				info.Limits = a.cfg.Limits // for "stormo doctor"
				if err := saveInfo(a.cfg.SpoolDir, info); err != nil {
					a.log.Error("save the node information", "err", err)
				}
				a.setInfo(info)
			} else {
				a.log.Error("the detection found nothing about this machine")
			}
		} else if known(info) {
			if info = a.cfg.Refresh(ctx, info); ctx.Err() != nil {
				return
			}
			a.setInfo(info)
		}
		if !sleep(ctx, min(a.cfg.HeartbeatEvery, max(time.Until(due), 0)+time.Millisecond)) {
			return
		}
	}
}

// setInfo is called at every refresh, so a new secret, or a new choice of whose
// jobs to take, is known at the next one.
func (a *agent) setInfo(info model.NodeInfo) {
	only, onlyErr := a.cfg.Only()
	switch before := a.cfg.Limits.Only; {
	case onlyErr != nil:
		// What is reported stays: without a list the node would look like everybody's.
		if onlyErr.Error() != a.onlyErr {
			a.log.Error("cannot read whose jobs this node takes: it asks for no work until it can", "err", onlyErr)
		}
	case !slices.Equal(only, before):
		a.log.Info("whose jobs this node takes has changed", "before", before, "now", only)
		a.cfg.Limits.Only = only
	}
	a.onlyErr = ""
	if onlyErr != nil {
		a.onlyErr = onlyErr.Error()
	}
	names, err := secretNames(a.cfg.SecretsDir)
	info.Secrets, info.Limits = names, a.cfg.Limits
	if info.Limits.Power == model.PowerIgnore {
		info.PowerIssues = slices.DeleteFunc(slices.Clone(info.PowerIssues), func(s string) bool { return s == "running on battery" })
	}
	text := ""
	if err != nil {
		text = err.Error()
	}
	if text != a.secretsErr && text != "" { // once, not at every refresh
		a.log.Error("no job gets these secrets", "err", text)
	}
	a.secretsErr = text
	a.mu.Lock()
	defer a.wakePolls()
	defer a.mu.Unlock()
	if !known(a.info) {
		close(a.ready)
	}
	a.info, a.unread = info, onlyErr != nil
}

// known tells information about a machine from none. The coordinator would take
// an empty one for a machine without any tool.
func known(i model.NodeInfo) bool { return len(i.OS) > 0 }

// unknowns names what could not be determined.
func unknowns(i model.NodeInfo) []string {
	var out []string
	if slices.Contains(i.Devices, model.Unknown) {
		out = append(out, "devices")
	}
	for _, tool := range slices.Sorted(maps.Keys(i.Tools)) {
		if i.Tools[tool] == model.Unknown {
			out = append(out, "tool "+tool)
		}
	}
	return out
}

// keepKnown returns what was found, with the old value of what is there but
// could not be determined this time.
func keepKnown(old, found model.NodeInfo) model.NodeInfo {
	found.Tools = maps.Clone(found.Tools)
	for tool, version := range found.Tools {
		if v, ok := old.Tools[tool]; ok && version == model.Unknown {
			found.Tools[tool] = v
		}
	}
	if len(old.Devices) > 0 && slices.Contains(found.Devices, model.Unknown) {
		found.Devices = slices.Clone(old.Devices)
	}
	return found
}

func infoFile(spool string) string { return filepath.Join(spool, "node.json") }

func saveInfo(spool string, info model.NodeInfo) error {
	return writeJSON(infoFile(spool), info)
}

func loadInfo(spool string) (info model.NodeInfo, ok bool) {
	b, err := nowait.ReadFile(infoFile(spool))
	if err != nil || json.Unmarshal(b, &info) != nil {
		return model.NodeInfo{}, false // the first detection replaces it
	}
	return info, known(info)
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return archive.WriteAtomic(path, 0o600, func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
}

// SavedLimits returns the limits the agent of a spool was last started with, or
// none.
func SavedLimits(spool string) model.NodeLimits {
	info, _ := loadInfo(spool)
	return info.Limits
}

// warmProjects lists the folders with a synced workspace, most recent first, by
// the name model.WorkspaceName gives them. A sync rewrites state.json.
func warmProjects(root string) []string {
	last := map[string]time.Time{}
	tree := os.DirFS(root)
	files, _ := fs.Glob(tree, "*/lane-*/meta/state.json") // only a bad pattern is an error
	for _, file := range files {
		folder, _, _ := strings.Cut(file, "/")
		info, err := fs.Stat(tree, file)
		if err == nil && workspace.ValidFolder(folder) && info.ModTime().After(last[folder]) {
			last[folder] = info.ModTime()
		}
	}
	return slices.SortedFunc(maps.Keys(last), func(a, b string) int {
		return cmp.Or(last[b].Compare(last[a]), cmp.Compare(a, b))
	})
}

func (a *agent) refreshProjects() {
	projects := warmProjects(a.cfg.WorkRoot)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.projects = projects
}

// prunes removes the services left by jobs of this agent that no longer run.
func (a *agent) prunes(ctx context.Context) {
	if !wait(ctx, a.ready) {
		return
	}
	for {
		a.mu.Lock()
		docker := a.info.DockerRunning
		a.mu.Unlock()
		if docker {
			if err := a.prune(ctx); err != nil && ctx.Err() == nil {
				a.log.Warn("remove leftover services", "err", err)
			}
		}
		if !sleep(ctx, pruneEvery) {
			return
		}
	}
}

func (a *agent) prune(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, pruneLimit)
	defer cancel()
	done := make(chan struct{})
	active := map[string]bool{}
	a.mu.Lock()
	a.pruning = done
	for _, at := range a.attempts {
		if at.running {
			active[at.Job] = true
		}
	}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.pruning = nil
		a.mu.Unlock()
		close(done)
	}()
	return services.PruneOrphans(ctx, a.cfg.WorkRoot, active)
}

// awaitPrune waits for a prune that may not know the caller's job, which must be
// among the attempts already: then the next prune knows it. It returns false if
// ctx ends.
func (a *agent) awaitPrune(ctx context.Context) bool {
	a.mu.Lock()
	pruning := a.pruning
	a.mu.Unlock()
	return pruning == nil && ctx.Err() == nil || pruning != nil && wait(ctx, pruning)
}

// wait returns true once c delivers or closes, false if ctx ends first.
func wait(ctx context.Context, c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	case <-ctx.Done():
		return false
	}
}

// sleep returns false if ctx ends first.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// backoff is a wait that grows from 1 s to 60 s.
type backoff struct{ last time.Duration }

func (b *backoff) next() time.Duration {
	b.last = min(max(2*b.last, time.Second), time.Minute)
	return b.last
}

func (b *backoff) wait(ctx context.Context) bool { return sleep(ctx, b.next()) }
