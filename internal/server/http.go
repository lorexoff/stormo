package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/store"
)

const (
	defaultPollWait = 30 * time.Second

	maxJSON     = 1 << 20
	maxManifest = 64 << 20
	maxLogBlock = 1 << 20
	maxJoin     = 4 << 10
	joinLimit   = 10 * time.Second

	// Who opens a route that is not for the accesses.
	roleAnyone model.Role = "anyone"
	roleNode   model.Role = "node"
)

type handler struct{ *Core }

// routes is the only way to a handler: each one says who opens it.
type routes struct {
	mux  *http.ServeMux
	list []struct {
		role    model.Role // the least one, for those of the accesses
		pattern string
	}
}

// add panics without a role, as the mux does with a wrong pattern: such a
// coordinator does not start.
func (rs *routes) add(role model.Role, pattern string, h http.Handler) {
	if !role.Valid() && role != roleNode && role != roleAnyone {
		panic(fmt.Sprintf("route %s: %q is not a role", pattern, role))
	}
	rs.mux.Handle(pattern, h)
	rs.list = append(rs.list, struct {
		role    model.Role
		pattern string
	}{role, pattern})
}

// Handler serves the CLI and the node agents. To shut down, cancel the requests'
// contexts, which ends the open polls, then call Core.Close.
func Handler(c *Core) http.Handler {
	mux := newRoutes(c).mux
	// Before anything is checked: without this, a body that never comes holds
	// the connection for ever, also after the request is refused.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setReadDeadline(w, time.Now().Add(c.strangerWait))
		mux.ServeHTTP(w, r)
	})
}

// newRoutes registers every route with who opens it. A node token opens only the
// agent routes, because the jobs on a node could read it, and an access never
// opens those.
func newRoutes(c *Core) *routes {
	h := &handler{c}
	rs := &routes{mux: http.NewServeMux()}
	rs.add(roleAnyone, "GET /healthz", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") }))
	rs.add(roleAnyone, "GET /readyz", http.HandlerFunc(h.readyz))
	// Prometheus sends a token but not the protocol of Stormo.
	rs.add(model.RoleViewer, "GET /metrics", h.answer(h.allow(model.RoleViewer, maxJSON, h.metrics)))
	rs.add(roleAnyone, "/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.fail(w, r, fmt.Errorf("route %s %s: %w", r.Method, r.URL.Path, store.ErrNotFound))
	}))

	client := func(least model.Role, pattern string, limit int64, serve clientFunc) {
		rs.add(least, pattern, h.guard(h.allow(least, limit, serve)))
	}
	client(model.RoleUser, "POST /v1/snapshots", maxManifest, h.postSnapshot)
	client(model.RoleUser, "POST /v1/blobs", api.MaxStreamRequest, h.postBlobs)
	client(model.RoleUser, "POST /v1/jobs", maxJSON, h.postJob)
	client(model.RoleViewer, "GET /v1/jobs/{id}", maxJSON, h.getJob)
	client(model.RoleViewer, "GET /v1/jobs/{id}/log", maxJSON, h.getLog)
	client(model.RoleViewer, "GET /v1/jobs/{id}/artifacts", maxJSON, h.getArtifacts)
	client(model.RoleViewer, "GET /v1/jobs/{id}/artifacts/{path...}", maxJSON, h.getArtifact)
	client(model.RoleUser, "POST /v1/jobs/{id}/cancel", maxJSON, h.cancelJob)
	client(model.RoleViewer, "GET /v1/last-run", maxJSON, h.getLastRun)
	client(model.RoleViewer, "GET /v1/status", maxJSON, h.getStatus)
	client(model.RoleAdmin, "POST /v1/nodes/enroll", maxJSON, h.enrollNode)
	client(model.RoleAdmin, "POST /v1/nodes/{id}/drain", maxJSON, h.drainNode(true))
	client(model.RoleAdmin, "POST /v1/nodes/{id}/resume", maxJSON, h.drainNode(false))
	client(model.RoleAdmin, "DELETE /v1/nodes/{id}", maxJSON, h.deleteNode)
	client(model.RoleAdmin, "POST /v1/tokens", maxJSON, h.postToken)
	client(model.RoleAdmin, "GET /v1/tokens", maxJSON, h.getTokens)
	client(model.RoleAdmin, "DELETE /v1/tokens/{name}", maxJSON, h.deleteToken)
	client(model.RoleAdmin, "GET /v1/audit", maxJSON, h.getAudit)

	agent := func(pattern string, limit int64, serve func(w http.ResponseWriter, r *http.Request, who caller) error) {
		rs.add(roleNode, pattern, h.guard(func(w http.ResponseWriter, r *http.Request) error {
			since := h.registrations() // before the token is checked
			node, err := h.nodeOf(r)
			who := caller{node, since, hash([]byte(bearer(r)))}
			if err == nil {
				known(w)
				err = limitBody(w, r, limit)
			}
			if err == nil {
				err = h.check(who) // the client decides how long the body takes
			}
			if err != nil {
				return err
			}
			return serve(w, r.WithContext(store.As(r.Context(), "node:"+node)), who)
		}))
	}
	rs.add(roleAnyone, "POST /v1/agent/join", h.guard(h.join))
	agent("POST /v1/agent/poll", maxJSON, h.postPoll)
	agent("POST /v1/agent/heartbeat", maxJSON, h.heartbeat)
	agent("POST /v1/agent/leases/{lease}/confirm", maxJSON, h.confirm)
	agent("POST /v1/agent/leases/{lease}/log", maxLogBlock, h.postLog)
	agent("PUT /v1/agent/leases/{lease}/artifacts/{path...}", c.artifactQuota, h.putArtifact)
	agent("POST /v1/agent/leases/{lease}/complete", maxJSON, h.complete)
	agent("GET /v1/agent/snapshots/{id}", maxJSON, h.getManifest)
	agent("POST /v1/agent/blobs", maxJSON, h.sendBlobs)
	return rs
}

// known lifts the limit of a request whose token was accepted: uploads and
// polls are long.
func known(w http.ResponseWriter) { setReadDeadline(w, time.Time{}) }

func setReadDeadline(w http.ResponseWriter, t time.Time) {
	_ = http.NewResponseController(w).SetReadDeadline(t) // without a network there is none
}

// guard checks the protocol and turns errors into answers.
func (h *handler) guard(serve func(http.ResponseWriter, *http.Request) error) http.Handler {
	return h.answer(func(w http.ResponseWriter, r *http.Request) error {
		if err := checkProtocol(r); err != nil {
			return err
		}
		return serve(w, r)
	})
}

// answer turns errors into answers.
func (h *handler) answer(serve func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(api.HeaderProtocol, strconv.Itoa(api.Protocol))
		if err := serve(w, r); err != nil {
			h.fail(w, r, err)
		}
	})
}

// limitBody refuses a body over the limit, at once if its size is declared.
// Small bodies are read here, before the request has any effect, also where none
// is expected. The server notices that a client is gone only after that.
func limitBody(w http.ResponseWriter, r *http.Request, limit int64) error {
	if r.ContentLength > limit {
		return fmt.Errorf("body over %d bytes: %w", limit, errTooLarge)
	}
	r.Body = requestBody{http.MaxBytesReader(w, r.Body, limit)}
	if limit > maxJSON {
		return nil
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("read the request: %w", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	return nil
}

// requestBody marks read errors as the client's.
type requestBody struct{ io.ReadCloser }

func (b requestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = fmt.Errorf("%w: %w", errBody, err)
	}
	return n, err
}

var (
	errBody     = errors.New("the request did not arrive in full")
	errProtocol = errors.New("different protocol")
	errToken    = errors.New("missing or wrong token for this route")
)

func checkProtocol(r *http.Request) error {
	got := r.Header.Get(api.HeaderProtocol)
	n, err := strconv.Atoi(got)
	switch {
	case err == nil && n == api.Protocol:
		return nil
	case err == nil && n > api.Protocol:
		return fmt.Errorf("%w: request %d, coordinator %d; update stormo on the coordinator", errProtocol, n, api.Protocol)
	}
	return fmt.Errorf("%w: request %q, coordinator %d; update stormo on the machine that sent the request", errProtocol, got, api.Protocol)
}

// bearer returns the token of a request, or "".
func bearer(r *http.Request) string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return token
}

// nodeOf finds the node by the hash of its token. How long the lookup takes can
// only tell about the hash, which does not lead back to the token.
func (h *handler) nodeOf(r *http.Request) (string, error) {
	token := bearer(r)
	if token == "" {
		return "", errToken
	}
	n, err := h.store.NodeByToken(r.Context(), hash([]byte(token)))
	if errors.Is(err, store.ErrNotFound) {
		return "", errToken
	}
	return n.ID, err
}

// classify returns the HTTP status and the exit code for an error.
func classify(err error) (status, exitCode int) {
	var refusal *Refusal
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &refusal):
		switch refusal.ExitCode {
		case model.ExitNoNode:
			return http.StatusUnprocessableEntity, refusal.ExitCode
		case model.ExitInfra:
			return http.StatusConflict, refusal.ExitCode
		}
		return http.StatusBadRequest, refusal.ExitCode
	case errors.Is(err, errProtocol):
		return http.StatusUpgradeRequired, model.ExitConfig
	case errors.Is(err, errToken), errors.Is(err, errRevoked), errors.Is(err, errAccessRevoked), errors.Is(err, errAccessExpired):
		return http.StatusUnauthorized, model.ExitConfig
	case errors.Is(err, errCode), errors.Is(err, errForbidden):
		return http.StatusForbidden, model.ExitConfig
	case errors.Is(err, errTooLarge), errors.Is(err, api.ErrStreamLimit), errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge, model.ExitConfig
	case errors.Is(err, errBody), errors.Is(err, api.ErrStream):
		return http.StatusBadRequest, model.ExitInfra
	case errors.Is(err, store.ErrLeaseLost):
		return http.StatusConflict, model.ExitInfra
	case errors.Is(err, store.ErrExists), errors.Is(err, store.ErrLastAdmin):
		return http.StatusConflict, model.ExitConfig
	case errors.Is(err, store.ErrNotFound), errors.Is(err, archive.ErrNotFound):
		return http.StatusNotFound, model.ExitConfig
	case errors.Is(err, archive.ErrInvalid):
		return http.StatusBadRequest, model.ExitConfig
	case errors.Is(err, archive.ErrHash):
		return http.StatusBadRequest, model.ExitInfra
	case diskFull(err):
		return http.StatusInsufficientStorage, model.ExitInfra
	case errors.Is(err, errClosed):
		return http.StatusServiceUnavailable, model.ExitInfra
	}
	return http.StatusInternalServerError, model.ExitInfra
}

func diskFull(err error) bool {
	const sqliteFull = 13 // SQLITE_FULL; the higher bits tell variants apart
	var sqlite interface{ Code() int }
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) ||
		errors.As(err, &sqlite) && sqlite.Code()&0xff == sqliteFull
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, exitCode := classify(err)
	if status >= 500 && r.Context().Err() == nil {
		// The pattern, not the path: a path can hold a lease.
		h.log.Error("request failed", "route", r.Pattern, "status", status, "err", err)
	}
	b, _ := json.Marshal(api.Error{Error: err.Error(), ExitCode: exitCode}) // a string and a number always encode
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// decode reads a JSON body to its end, so that the size limit holds.
func decode(r *http.Request, v any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("read the request: %w", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return refuse(model.ExitConfig, "invalid request: %v", err)
	}
	return nil
}

func sendJSON(w http.ResponseWriter, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b) // the client is gone
	return nil
}

func noContent(w http.ResponseWriter, err error) error {
	if err == nil {
		w.WriteHeader(http.StatusNoContent)
	}
	return err
}

// stream sends a content. An error after the first byte can only be shown by
// breaking the connection, or the client would take a part for the whole.
func (h *handler) stream(w http.ResponseWriter, r *http.Request, content io.Reader) error {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := io.Copy(w, whileValid{r.Context(), content}); err != nil {
		h.abort(r, err)
	}
	return nil
}

// whileValid reads until the access of the request ends.
type whileValid struct {
	ctx context.Context
	r   io.Reader
}

func (v whileValid) Read(p []byte) (int, error) {
	if err := ended(v.ctx); err != nil {
		return 0, err
	}
	return v.r.Read(p)
}

func (h *handler) abort(r *http.Request, err error) {
	if r.Context().Err() == nil {
		h.log.Error("download interrupted", "route", r.Pattern, "err", err)
	}
	panic(http.ErrAbortHandler)
}

func (h *handler) postSnapshot(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	var m snapshot.Manifest
	if err := decode(r, &m); err != nil {
		return err
	}
	res, err := h.PutSnapshot(m)
	if err != nil {
		return err
	}
	return sendJSON(w, res)
}

// postBlobs stores each content as it arrives: after a failure the snapshot
// lacks only the others.
func (h *handler) postBlobs(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	s := newStorer(h.PutBlob)
	err := api.ReadContents(r.Body, s.store)
	if failed := s.wait(); err == nil {
		err = failed
	}
	return noContent(w, err)
}

func (h *handler) postJob(w http.ResponseWriter, r *http.Request, who model.Access) error {
	var req api.SubmitRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	res, err := h.Submit(r.Context(), who.Name, req)
	if err != nil {
		return err
	}
	return sendJSON(w, res)
}

func (h *handler) getLastRun(w http.ResponseWriter, r *http.Request, who model.Access) error {
	q := r.URL.Query()
	j, err := h.LastRun(r.Context(), who.Name, q.Get("project"), q.Get("name"), q.Get("source"))
	if err != nil {
		return err
	}
	return sendJSON(w, j)
}

func (h *handler) getJob(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	v, err := h.Job(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return sendJSON(w, v)
}

func (h *handler) getLog(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	from, err := offset(r, "from", "0")
	if err != nil {
		return err
	}
	lease, f, err := h.openLog(r.Context(), r.PathValue("id"), from)
	if err != nil {
		return err
	}
	setLease(w, lease)
	if f == nil {
		return h.stream(w, r, strings.NewReader(""))
	}
	defer f.Close()
	return h.stream(w, r, f)
}

func (h *handler) getArtifacts(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	lease, names, err := h.artifacts(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	setLease(w, lease)
	return sendJSON(w, names)
}

func (h *handler) getArtifact(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	lease, f, err := h.openArtifact(r.Context(), r.PathValue("id"), r.PathValue("path"))
	if err != nil {
		return err
	}
	defer f.Close()
	setLease(w, lease)
	return h.stream(w, r, f)
}

func setLease(w http.ResponseWriter, lease string) {
	if lease != "" {
		w.Header().Set(api.HeaderLease, lease)
	}
}

func (h *handler) cancelJob(w http.ResponseWriter, r *http.Request, who model.Access) error {
	return noContent(w, h.cancelAs(r.Context(), who, r.PathValue("id")))
}

func (h *handler) getStatus(w http.ResponseWriter, r *http.Request, who model.Access) error {
	s, err := h.Status(r.Context())
	if err != nil {
		return err
	}
	s.Access = &api.OwnAccess{Name: who.Name, Role: who.Role, Expires: who.Expires}
	return sendJSON(w, s)
}

func (h *handler) enrollNode(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	var req api.EnrollRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	access, err := h.Enroll(r.Context(), req.ID, req.Replace)
	if err != nil {
		return err
	}
	return sendJSON(w, api.EnrollResponse{Access: access.String()})
}

// join serves anybody: the code is the proof, and little is read to get it.
func (h *handler) join(w http.ResponseWriter, r *http.Request) error {
	setReadDeadline(w, time.Now().Add(h.strangerWait))
	if err := limitBody(w, r, maxJoin); err != nil {
		return err
	}
	var req api.JoinRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	return noContent(w, h.Join(r.Context(), req.Code, req.TokenHash))
}

func (h *handler) drainNode(drained bool) clientFunc {
	return func(w http.ResponseWriter, r *http.Request, _ model.Access) error {
		return noContent(w, h.SetDrained(r.Context(), r.PathValue("id"), drained))
	}
}

func (h *handler) deleteNode(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	return noContent(w, h.RemoveNode(r.Context(), r.PathValue("id")))
}

func (h *handler) postToken(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	var req api.TokenRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	validity, err := seconds(req.Seconds)
	if err != nil {
		return err
	}
	access, err := h.CreateAccess(r.Context(), req.Name, req.Role, validity)
	if err != nil {
		return err
	}
	return sendJSON(w, api.TokenResponse{Access: access.String()})
}

// seconds is a duration that a client asks for, ten years at most.
func seconds(n int64) (time.Duration, error) {
	if n < 0 || n > int64(maxValidity/time.Second) {
		return 0, refuse(model.ExitConfig, "invalid number of seconds %d: ten years is the most", n)
	}
	return time.Duration(n) * time.Second, nil
}

func (h *handler) getTokens(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	all, err := h.store.Accesses(r.Context())
	if err != nil {
		return err
	}
	return sendJSON(w, api.TokenList{Tokens: append([]model.Access{}, all...)})
}

func (h *handler) deleteToken(w http.ResponseWriter, r *http.Request, who model.Access) error {
	name := r.PathValue("name")
	if name == who.Name { // then this request ends too
		w.Header().Set("Connection", "close")
	}
	gone, err := h.RevokeAccess(r.Context(), name)
	if err != nil {
		return err
	}
	res := api.RevokeResponse{Invitations: gone.Invitations}
	if a := gone.LastAdmin; a.Name != "" {
		res.LastAdmin = &api.OwnAccess{Name: a.Name, Role: a.Role, Expires: a.Expires}
	}
	return sendJSON(w, res)
}

// getAudit sends the rows of the last seconds, or all of them, until a time or
// until some seconds ago.
func (h *handler) getAudit(w http.ResponseWriter, r *http.Request, _ model.Access) error {
	n, err := offset(r, "seconds", "0")
	if err != nil {
		return err
	}
	last, err := seconds(n)
	if err != nil {
		return err
	}
	var since time.Time
	if last > 0 {
		since = h.cfg.Now().Add(-last)
	}
	var until time.Time
	if s := r.URL.Query().Get("until"); s != "" {
		if until, err = time.Parse(time.RFC3339Nano, s); err != nil {
			n, err := offset(r, "until", "")
			if err != nil {
				return err
			}
			ago, err := seconds(n)
			if err != nil {
				return err
			}
			until = h.cfg.Now().Add(-ago)
		}
	}
	events, more, err := h.store.Audit(r.Context(), since, until, maxEvents)
	if err != nil {
		return err
	}
	return sendJSON(w, api.AuditLog{Events: append([]model.Event{}, events...), More: more})
}

func (h *handler) postPoll(w http.ResponseWriter, r *http.Request, who caller) error {
	ctx, cancel := context.WithTimeout(r.Context(), h.pollWait)
	defer cancel()
	a, err := h.poll(ctx, who)
	if err != nil || a == nil {
		return noContent(w, err)
	}
	return sendJSON(w, a)
}

func (h *handler) heartbeat(w http.ResponseWriter, r *http.Request, who caller) error {
	var req api.HeartbeatRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	res, err := h.Core.heartbeat(r.Context(), who, req)
	if err != nil {
		return err
	}
	return sendJSON(w, res)
}

func (h *handler) confirm(w http.ResponseWriter, r *http.Request, who caller) error {
	return noContent(w, h.Confirm(r.Context(), who.node, r.PathValue("lease")))
}

func (h *handler) complete(w http.ResponseWriter, r *http.Request, who caller) error {
	var o model.Outcome
	if err := decode(r, &o); err != nil {
		return err
	}
	return noContent(w, h.Complete(r.Context(), who.node, r.PathValue("lease"), o))
}

func (h *handler) postLog(w http.ResponseWriter, r *http.Request, who caller) error {
	at, err := offset(r, "offset", "")
	if err != nil {
		return err
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("read the log block: %w", err)
	}
	return noContent(w, h.writeLog(r.Context(), who, r.PathValue("lease"), at, b))
}

func offset(r *http.Request, name, missing string) (int64, error) {
	s := r.URL.Query().Get(name)
	if s == "" {
		s = missing
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, refuse(model.ExitConfig, "invalid %s %q", name, s)
	}
	return n, nil
}

func (h *handler) putArtifact(w http.ResponseWriter, r *http.Request, who caller) error {
	return noContent(w, h.saveArtifact(r.Context(), who, r.PathValue("lease"), r.PathValue("path"), r.Body))
}

func (h *handler) getManifest(w http.ResponseWriter, r *http.Request, who caller) error {
	m, err := h.snapshotOf(r.Context(), who.node, r.PathValue("id"))
	if err != nil {
		return err
	}
	return sendJSON(w, m)
}

// sendBlobs sends contents of the snapshot of a job to the node that has it,
// until all are sent or the stream is full. An error after the first byte can
// only be shown by breaking the connection.
func (h *handler) sendBlobs(w http.ResponseWriter, r *http.Request, who caller) error {
	var req api.ContentsRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if len(req.SHA256) > api.MaxContents {
		return api.ErrStreamLimit
	}
	if err := h.checkContents(r.Context(), who.node, req); err != nil {
		return err
	}
	out := api.NewContentWriter(w)
	out.Limit = h.maxStream
	send := func(sha string) (more bool, err error) {
		if err := h.check(who); err != nil {
			return false, err
		}
		c, err := h.archive.Blob(sha)
		if err != nil {
			return false, err
		}
		defer c.Close()
		if !out.Fits(c.Size) {
			return false, nil
		}
		return true, out.Add(sha, c.Size, c)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	for i, sha := range req.SHA256 {
		more, err := send(sha)
		if err != nil && i == 0 && errors.Is(err, archive.ErrNotFound) {
			return err // nothing is on its way yet
		}
		if err != nil {
			h.abort(r, err)
		}
		if !more {
			break
		}
	}
	if err := out.Close(); err != nil {
		h.abort(r, err)
	}
	return nil
}
