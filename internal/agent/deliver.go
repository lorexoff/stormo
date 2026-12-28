package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// Limits of each request.
const (
	beatLimit  = 8 * time.Second
	callLimit  = 10 * time.Second
	pollLimit  = 40 * time.Second
	logLimit   = 30 * time.Second
	stallLimit = 30 * time.Second // without progress, for files of any size
)

const (
	streamEvery = time.Second
	logBlock    = 512 << 10
	// stopLimit is how long a stopping agent tries to deliver.
	stopLimit = 10 * time.Second
	// lastLogLimit leaves most of that time to the result.
	lastLogLimit = 3 * time.Second

	stageArtifacts = "artifacts"
	maxText        = 32 << 10 // of a reason or summary; complete takes 1 MiB in all
	maxNamed       = 20       // missing files named in a reason or summary
	maxAnswer      = 128 << 20
)

// record is attempt.json. The directory alone already means that the lease was
// confirmed; without a result, the agent died while the job ran.
//
//	<spool>/node.json            last detected information
//	<spool>/lock                 held by the running agent
//	<spool>/<lease>/attempt.json this record
//	<spool>/<lease>/log          output of the job
//	<spool>/<lease>/artifact-N   content of Artifacts[N]
type record struct {
	Job string `json:"job"`
	// Who gave the job: the fingerprint of the coordinator, or its URL where the
	// system trusts its certificate. Empty in the records of older versions,
	// which belong to the present one.
	Coordinator string         `json:"coordinator,omitempty"`
	Outcome     *model.Outcome `json:"outcome,omitempty"`
	Artifacts   []string       `json:"artifacts,omitempty"`
	Missing     []string       `json:"missing,omitempty"` // what could not be kept, with the reason
	LogSent     int64          `json:"log_sent,omitempty"`
}

func (r record) save(dir string) error { return writeJSON(filepath.Join(dir, "attempt.json"), r) }

func artifactFile(dir string, n int) string { return filepath.Join(dir, "artifact-"+strconv.Itoa(n)) }

func (at *attempt) logFile() string { return filepath.Join(at.dir, "log") }

// coordinator names the one this agent works for, as records keep it.
func (a *agent) coordinator() string { return cmp.Or(a.cfg.Fingerprint, a.cfg.URL) }

// loadSpool finds the attempts an earlier run left behind.
func (a *agent) loadSpool() error {
	entries, err := os.ReadDir(a.cfg.SpoolDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !leaseName.MatchString(e.Name()) {
			continue
		}
		at := &attempt{lease: e.Name(), dir: filepath.Join(a.cfg.SpoolDir, e.Name())}
		b, err := nowait.ReadFile(filepath.Join(at.dir, "attempt.json"))
		if err == nil {
			err = json.Unmarshal(b, &at.record)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			a.log.Error("unreadable attempt in the spool", "err", pathless(err))
			at.record = record{}
		}
		if at.Coordinator != "" && at.Coordinator != a.coordinator() {
			// It stays as it is: that one may be joined again.
			a.log.Warn("a result of another coordinator stays in the spool, in the folder whose attempt.json names this job: "+
				"delete that folder if you do not need it", "job", at.Job, "spool", a.cfg.SpoolDir)
			continue
		}
		if at.Outcome == nil {
			o := stopped()
			at.Outcome = &o
		}
		a.attempts[at.lease] = at
	}
	return nil
}

// keepArtifacts copies the files a job produced into the spool and notes those
// it cannot keep. It gives up, with an error, when the disk is full or ctx ends.
func (a *agent) keepArtifacts(ctx context.Context, at *attempt, workspace string, names []string) error {
	giveUp := func(left []string, err error) error {
		why := err
		if ctx.Err() != nil {
			why = errors.New("the agent stopped before it was copied")
		}
		for _, name := range left {
			at.Missing = append(at.Missing, missed(name, why))
		}
		return err
	}
	root, err := nowait.Root(workspace)
	if err != nil {
		return giveUp(names, err)
	}
	defer root.Close()
	for i, name := range names {
		err := a.keepFile(ctx, root, name, artifactFile(at.dir, len(at.Artifacts)))
		switch {
		case err == nil:
			at.Artifacts = append(at.Artifacts, name)
		case diskFull(err) || ctx.Err() != nil:
			return giveUp(names[i:], err)
		default:
			at.Missing = append(at.Missing, missed(name, err))
		}
	}
	return nil
}

// missed says what is missing and why, short enough for a line of a summary.
func missed(name string, why error) string {
	reason := strings.ReplaceAll(pathless(why).Error(), "\n", "; ") // joined errors
	return cut(name, 1<<10) + ": " + cut(reason, 256)
}

// keepFile goes through root, which refuses links that leave the workspace.
func keepFile(ctx context.Context, root *os.Root, name, target string) error {
	// Without O_NONBLOCK, opening a pipe waits for its other end.
	in, err := root.OpenFile(filepath.FromSlash(name), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	out, err := nowait.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC) // a job can name it beforehand
	if err != nil {
		return err
	}
	// Something the job left running may still be writing: up to its size now.
	err = copyAll(ctx, out, io.LimitReader(in, info.Size()))
	// Synced, or a power cut could leave a result with damaged artifacts.
	return errors.Join(err, out.Sync(), out.Close())
}

// copyAll copies until ctx ends.
func copyAll(ctx context.Context, w io.Writer, r io.Reader) error {
	_, err := io.Copy(w, untilDone{ctx, r})
	return err
}

type untilDone struct {
	ctx context.Context
	r   io.Reader
}

func (u untilDone) Read(p []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.r.Read(p)
}

var leaseInPath = regexp.MustCompile(`[0-9a-f]{32}`)

// pathless drops the paths that hold a lease from file errors, also from joined
// ones. Other errors stay as they are.
func pathless(err error) error {
	clean, _ := dropPaths(err)
	return clean
}

func dropPaths(err error) (_ error, changed bool) {
	switch e := err.(type) { //nolint:errorlint // it walks the tree itself
	case *os.PathError:
		if leaseInPath.MatchString(e.Path) {
			return fmt.Errorf("%s: %w", e.Op, e.Err), true
		}
	case *os.LinkError:
		if leaseInPath.MatchString(e.Old + e.New) {
			return fmt.Errorf("%s: %w", e.Op, e.Err), true
		}
	case interface{ Unwrap() []error }:
		var all []error
		for _, one := range e.Unwrap() {
			clean, dropped := dropPaths(one)
			all, changed = append(all, clean), changed || dropped
		}
		if changed {
			return errors.Join(all...), true
		}
	case interface{ Unwrap() error }:
		// The text around it repeats the path.
		if clean, dropped := dropPaths(e.Unwrap()); dropped {
			return clean, true
		}
	}
	return err, false
}

// streamLog sends the log while the job runs. The rest goes with the delivery.
func (a *agent) streamLog(ctx context.Context, at *attempt) {
	var failures backoff
	for pause := streamEvery; sleep(ctx, pause); {
		pause = streamEvery
		err := a.sendLog(ctx, at)
		switch {
		case ctx.Err() != nil:
			return
		case isLost(err):
			a.lose(at.lease)
			return
		case isRefused(err):
			return
		case err != nil:
			a.logFailure("send the log", at.Job, err)
			pause = failures.next()
		default:
			failures = backoff{}
		}
	}
}

// sendLog sends what was added to the log, block by block.
func (a *agent) sendLog(ctx context.Context, at *attempt) error {
	f, err := nowait.Open(at.logFile()) // a job can replace what is in the spool
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return localError{err}
	}
	defer f.Close()
	buf := make([]byte, logBlock)
	for {
		n, err := f.ReadAt(buf, at.LogSent)
		if n == 0 {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return localError{err}
		}
		path := leasePath(at.lease, "log") + "?offset=" + strconv.FormatInt(at.LogSent, 10)
		if err := a.call(ctx, logLimit, "POST", path, buf[:n], nil); err != nil {
			return err
		}
		at.LogSent += int64(n)
	}
}

// deliver sends the rest of the log, the artifacts and then the result, which
// closes the attempt. It returns when that is done, when the lease is lost or
// stopLimit after stopping ends, calling cancel to end ctx.
func (a *agent) deliver(stopping, ctx context.Context, cancel func(), at *attempt) {
	defer context.AfterFunc(stopping, func() { time.AfterFunc(stopLimit, cancel) })()
	err := errLost
	if !a.isLost(at) {
		err = a.send(ctx, at)
	}
	if isLost(err) {
		a.lose(at.lease)
	}
	if err == nil || a.isLost(at) {
		a.forget(at)
		return
	}
	if at.unsaved {
		a.log.Error("result not saved: the next start reports the job as interrupted", "job", at.Job)
		return
	}
	a.log.Info("result kept for the next start", "job", at.Job)
}

func (a *agent) send(ctx context.Context, at *attempt) error {
	o := *at.Outcome
	// Before sendFiles adds what is missing, which must stay.
	o.Reason, o.Summary = cut(o.Reason, maxText), cut(o.Summary, maxText)
	if o.Cause == model.CauseAgentStopped {
		// The job runs again elsewhere: what matters is to say so soon.
		last, cancel := context.WithTimeout(ctx, lastLogLimit)
		err := a.sendLog(last, at)
		cancel()
		if isLost(err) {
			return err
		}
	} else if err := a.sendFiles(ctx, at, &o); err != nil {
		return err
	}
	body, err := json.Marshal(o)
	if err != nil {
		return err
	}
	err = a.retry(ctx, "deliver the result", at.Job, 0, isLost, func() error {
		return a.call(ctx, callLimit, "POST", leasePath(at.lease, "complete"), body, nil)
	})
	if err == nil {
		a.log.Info("result delivered", "job", at.Job, "success", o.Success, "cause", o.Cause)
	}
	return err
}

// sendFiles sends log and artifacts. What cannot be delivered turns a success
// into a failure, except for the log alone; otherwise the result stays and says
// in its summary what is missing.
func (a *agent) sendFiles(ctx context.Context, at *attempt, o *model.Outcome) error {
	missing := slices.Clone(at.Missing)
	failure := model.Outcome{} // of a job that succeeded
	if len(missing) > 0 {
		failure = model.Outcome{Cause: model.CauseArtifacts, ExitCode: model.ExitJobFailed}
	}
	errFull := errors.New("the coordinator's disk is full")
	final := func(err error) bool { return isLost(err) || isRefused(err) || isFull(err) }

	full := false
	err := a.retry(ctx, "send the log", at.Job, 0, final, func() error { return a.sendLog(ctx, at) })
	switch {
	case isFull(err):
		full = true
		missing = append(missing, missed("the rest of the log", errFull))
	case isLocal(err) || isRefused(err):
		missing = append(missing, missed("the rest of the log", err)) // a success stays one
	case err != nil:
		return err
	}
	for n, name := range at.Artifacts {
		if full { // the others would only wait to be refused
			missing = append(missing, missed(name, errFull))
			continue
		}
		err := a.retry(ctx, "send an artifact", at.Job, 0, final, func() error { return a.sendArtifact(ctx, at, n, name) })
		switch {
		case isFull(err):
			full = true
			missing = append(missing, missed(name, errFull))
		case isLocal(err) || isRefused(err):
			failure = model.Outcome{Cause: model.CauseArtifacts, ExitCode: model.ExitJobFailed}
			missing = append(missing, missed(name, err))
		case err != nil:
			return err
		}
	}
	if full {
		failure = model.Outcome{Cause: model.CauseCoordinator, ExitCode: model.ExitInfra}
	}

	if len(missing) == 0 {
		return nil
	}
	more := ""
	if n := len(missing) - maxNamed; n > 0 {
		missing, more = missing[:maxNamed], fmt.Sprintf("; and %d more", n)
	}
	line := "not delivered: " + strings.Join(missing, "; ") + more
	a.log.Warn("the result is incomplete", "job", at.Job, "err", line)
	if o.Success && failure.Cause != model.CauseNone {
		failure.Stage, failure.Reason, failure.Summary = stageArtifacts, line, strings.TrimSpace(line+"\n"+o.Summary)
		failure.Tests, failure.Tools, failure.Partial = o.Tests, o.Tools, o.Partial
		*o = failure
	} else {
		o.Summary = strings.TrimSpace(o.Summary + "\n" + line)
	}
	return nil
}

func (a *agent) sendArtifact(ctx context.Context, at *attempt, n int, name string) error {
	f, err := nowait.Open(artifactFile(at.dir, n))
	if err != nil {
		return localError{err}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return localError{err}
	}
	parts := strings.Split(name, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	ctx, p := watch(ctx)
	defer p.stop()
	req, err := a.request(ctx, "PUT", leasePath(at.lease, "artifacts/"+strings.Join(parts, "/")), http.NoBody)
	if err != nil {
		return err
	}
	if info.Size() > 0 {
		req.Body, req.ContentLength = io.NopCloser(p.reader(f)), info.Size()
		req.Header.Set("Expect", "100-continue") // a refusal comes before the body
	}
	res, err := a.do(req)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

func cut(s string, limit int) string {
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strings.ToValidUTF8(s, "")
}

func leasePath(lease, rest string) string { return "/v1/agent/leases/" + lease + "/" + rest }

// statusError is an answer other than success.
type statusError struct {
	status, exitCode int
	message          string
}

func (e *statusError) Error() string { return fmt.Sprintf("%s (status %d)", e.message, e.status) }

// status returns the HTTP status behind err, or 0.
func status(err error) int {
	var s *statusError
	if errors.As(err, &s) {
		return s.status
	}
	return 0
}

// localError is a failure of this machine: asking again does not help.
type localError struct{ error }

func (e localError) Unwrap() error { return e.error }

var errLost error = &statusError{status: http.StatusConflict, message: "lease lost"}

func isLost(err error) bool    { return status(err) == http.StatusConflict }
func isMissing(err error) bool { return status(err) == http.StatusNotFound }
func isFull(err error) bool    { return status(err) == http.StatusInsufficientStorage }

func isLocal(err error) bool {
	var l localError
	return errors.As(err, &l)
}

// isRefused reports an answer that will not change. A 400 with the exit code of
// a fault only says that the body did not arrive in full.
func isRefused(err error) bool {
	var s *statusError
	return errors.As(err, &s) && (s.status == http.StatusRequestEntityTooLarge || s.status == http.StatusBadRequest && s.exitCode != model.ExitInfra)
}

// retry calls f with growing waits until it succeeds, fails for good or ctx
// ends. With a patience, it also gives up that long after the first failure.
func (a *agent) retry(ctx context.Context, what, job string, patience time.Duration, final func(error) bool, f func() error) error {
	var failures backoff
	var since time.Time
	for {
		err := f()
		if err == nil || final(err) || isLocal(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.logFailure(what, job, err)
		if since.IsZero() {
			since = time.Now()
		}
		if patience > 0 && time.Since(since) >= patience || !failures.wait(ctx) {
			return err
		}
	}
}

func (a *agent) logFailure(what, job string, err error) {
	err = pathless(err)
	log := a.log.Warn
	if s := status(err); s == http.StatusUnauthorized || s == http.StatusUpgradeRequired || errors.Is(err, tlsid.ErrFingerprint) {
		log = a.log.Error // only the user can solve it
	}
	if job == "" {
		log(what, "err", err)
		return
	}
	log(what, "job", job, "err", err)
}

func (a *agent) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.cfg.URL+path, body)
	if err != nil {
		return nil, bare(err)
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set(api.HeaderProtocol, strconv.Itoa(api.Protocol))
	return req, nil
}

// do sends a request. Without an error the caller closes the body.
func (a *agent) do(req *http.Request) (*http.Response, error) {
	res, err := a.client.Do(req)
	if err != nil {
		if cause := context.Cause(req.Context()); cause != nil {
			return nil, cause
		}
		return nil, bare(err)
	}
	if res.Header.Get(api.HeaderProtocol) == "" {
		// Whatever answers there, its status says nothing about a lease.
		_ = res.Body.Close()
		return nil, fmt.Errorf("not a stormo coordinator (it answered with status %d)", res.StatusCode)
	}
	if told := res.Header.Get(api.HeaderAddresses); told != "" && a.cfg.Told != nil {
		a.cfg.Told(told)
	}
	accepted := res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNoContent
	// A coordinator of another protocol refuses this agent and can say its version:
	// "stormo update" then knows where to go. An earlier one says none.
	if version := model.OneLine(res.Header.Get(api.HeaderVersion), 64); accepted || version != "" {
		a.mu.Lock()
		changed := a.state.Coordinator != version
		a.state.Coordinator = version
		a.mu.Unlock()
		if changed {
			a.tell()
		}
	}
	if accepted {
		return res, nil
	}
	defer res.Body.Close()
	var e api.Error
	b, _ := io.ReadAll(io.LimitReader(res.Body, maxText)) // the status is enough
	if json.Unmarshal(b, &e) != nil || e.Error == "" {
		e.Error = http.StatusText(res.StatusCode)
	}
	return nil, &statusError{res.StatusCode, e.ExitCode, e.Error}
}

// bare drops the URL from an error of the client: it can hold a lease.
func bare(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return u.Err
	}
	return err
}

// call sends a small request within a time limit. The answer goes to out, which
// stays as it is after a 204.
func (a *agent) call(ctx context.Context, limit time.Duration, method, path string, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := a.request(ctx, method, path, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	res, err := a.do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil || res.StatusCode == http.StatusNoContent {
		return nil
	}
	return decode(res.Body, out)
}

func decode(r io.Reader, v any) error { return json.NewDecoder(io.LimitReader(r, maxAnswer)).Decode(v) }

// download passes an answer of any size to read.
func (a *agent) download(ctx context.Context, method, path string, body []byte, read func(io.Reader) error) error {
	ctx, p := watch(ctx)
	defer p.stop()
	req, err := a.request(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	res, err := a.do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	err = read(p.reader(res.Body))
	if cause := context.Cause(ctx); err != nil && cause != nil && !isLocal(err) {
		return cause
	}
	return err
}

var errStalled = errors.New("no progress for 30 s")

// progress ends a transfer that stands still.
type progress struct {
	timer  *time.Timer
	cancel context.CancelCauseFunc
}

func watch(ctx context.Context) (context.Context, progress) {
	ctx, cancel := context.WithCancelCause(ctx)
	return ctx, progress{time.AfterFunc(stallLimit, func() { cancel(errStalled) }), cancel}
}

func (p progress) stop() {
	p.timer.Stop()
	p.cancel(nil)
}

func (p progress) reader(r io.Reader) io.Reader { return progressReader{r, p.timer} }

type progressReader struct {
	r     io.Reader
	timer *time.Timer
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.timer.Reset(stallLimit)
	}
	return n, err
}
