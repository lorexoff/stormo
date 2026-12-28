package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/store"
	"github.com/lorexoff/stormo/internal/tlsid"
)

const (
	maxValidity = 10 * 365 * 24 * time.Hour
	noteEvery   = time.Minute // at most one write for the uses of an access, and one for the refusals
	maxEvents   = 10000       // of the audit log, in one answer

	strangers = "unknown" // who sends requests with no token, or a wrong one
)

var (
	errAccessRevoked = errors.New("this access was revoked: ask an administrator for another one")
	errAccessExpired = errors.New("this access has expired: ask an administrator for another one")
	errForbidden     = errors.New("not allowed")
)

// accessKey names an access in the audit log and in Core.revoked. No node can
// have such a name.
func accessKey(name string) string { return "access:" + name }

// open counts a request of an access, by its accessKey, or of a node, until leave
// is called.
func (c *Core) open(who string) (leave func(), err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.requests[who] >= c.maxOpen {
		return nil, fmt.Errorf("%w: %d of %s are open, which is the most: try again in a moment", errBusy, c.maxOpen, strings.Replace(who, ":", " ", 1)) // access:ana
	}
	c.requests[who]++
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.requests[who]--; c.requests[who] == 0 {
			delete(c.requests, who)
		}
	}, nil
}

// hold waits for one of the places for manifests that go by key, as long as a
// request for one can last. Call leave when the manifest is no longer in memory.
func (c *Core) hold(ctx context.Context, key string, of int) (leave func(), err error) {
	c.mu.Lock()
	places := c.manifests[key]
	if places == nil {
		places = make(chan struct{}, of)
		c.manifests[key] = places
	}
	c.mu.Unlock()
	select {
	case places <- struct{}{}:
		// It can come from a request that ended with the access of this one too, which
		// is told a moment later: who ends them holds the lock until all know.
		c.mu.Lock()
		err := ctx.Err()
		c.mu.Unlock()
		if err != nil {
			<-places
			return nil, err
		}
		return func() { <-places }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(2 * c.bodyWait):
		return nil, fmt.Errorf("%w: uploads that came before (%s) do not go on: try again in a moment", errBusy, key)
	}
}

// visit is an open request of a client.
type visit struct {
	access model.Access
	end    func(why error) // must not block: it is called with Core.mu held
}

// enter registers a request, to be ended with its access. since is
// Core.registrations as it was before the token was checked. Call leave when the
// request is over: end is not called after that.
func (c *Core) enter(a model.Access, since uint64, end func(error)) (leave func(), err error) {
	v := &visit{a, end}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revoked[accessKey(a.Name)] > since {
		return nil, errAccessRevoked
	}
	c.visits[v] = struct{}{}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.visits, v)
	}, nil
}

// endExpired ends the open requests of the accesses that have expired.
func (c *Core) endExpired() {
	now := c.cfg.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for v := range c.visits {
		if at := v.access.Expires; !at.IsZero() && !now.Before(at) {
			v.end(errAccessExpired)
		}
	}
}

// LocalValid reports whether the token of the data directory opened the
// coordinator when it started: its access can have been revoked.
func (c *Core) LocalValid() bool { return c.localValid }

// CreateAccess returns what a client needs to connect with a new access, of
// which only a hash is kept. Without a validity it does not expire.
func (c *Core) CreateAccess(ctx context.Context, name string, role model.Role, validity time.Duration) (tlsid.Access, error) {
	token, err := addAccess(ctx, c.store, name, role, validity)
	if err != nil {
		return tlsid.Access{}, err
	}
	c.log.Info("access created", "access", name, "role", role)
	a := c.public
	a.Secret = token
	return a, nil
}

func addAccess(ctx context.Context, s *store.Store, name string, role model.Role, validity time.Duration) (token string, err error) {
	switch {
	case !config.ValidName(name):
		return "", refuse(model.ExitConfig, "invalid name %q: at most 63 lowercase letters, digits, dots, dashes and underscores", name)
	case !role.Valid():
		return "", refuse(model.ExitConfig, "invalid role %q: it must be admin, user or viewer", role)
	case validity < 0 || validity > maxValidity:
		return "", refuse(model.ExitConfig, "an access can last ten years at most")
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b) // it never fails
	token = hex.EncodeToString(b)
	err = s.AddAccess(ctx, name, hash([]byte(token)), role, validity)
	if errors.Is(err, store.ErrExists) {
		err = fmt.Errorf("access %s: %w: a name is never given twice, not even after it is revoked, "+
			"because jobs and the audit log go by it; choose another name%s", name, err, nextName(ctx, s, name))
	}
	return token, err
}

// nextName proposes, after a used name, the next free one of the same person.
func nextName(ctx context.Context, s *store.Store, used string) string {
	all, err := s.Accesses(ctx)
	if err != nil {
		return ""
	}
	person := model.Person(used)
	for n := 2; ; n++ {
		name := person + "." + strconv.Itoa(n)
		if !slices.ContainsFunc(all, func(a model.Access) bool { return a.Name == name }) {
			if !config.ValidName(name) {
				return "" // too long
			}
			return fmt.Sprintf(", such as %s for the same person: \"--only %s\" covers it", name, person)
		}
	}
}

// RevokeAccess ends an access, its open requests and its jobs.
func (c *Core) RevokeAccess(ctx context.Context, name string) (store.Revoked, error) {
	r, err := c.store.RevokeAccess(ctx, name)
	if errors.Is(err, store.ErrLastAdmin) {
		return r, fmt.Errorf("access %s: %w: create another one first, with \"stormo token create <name> --role admin\"", name, err)
	}
	if err != nil {
		return r, fmt.Errorf("access %q: %w", name, err)
	}
	c.log.Info("access revoked", "access", name, "invitations", r.Invitations, "jobs", len(r.Jobs))
	if len(r.Jobs) > 0 {
		c.signal()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revocations++
	c.revoked[accessKey(name)] = c.revocations
	for v := range c.visits {
		if v.access.Name == name {
			v.end(errAccessRevoked)
		}
	}
	return r, nil
}

// Recover creates an access in the data directory of a coordinator, whether that
// is running or not, and returns its token. Who can write there needs no other
// permission.
func Recover(ctx context.Context, dataDir, name string, role model.Role, validity time.Duration, now store.Clock) (token string, err error) {
	s, err := store.OpenExisting(filepath.Join(dataDir, "stormo.db"), now)
	if err != nil {
		return "", err
	}
	token, err = addAccess(store.As(ctx, "data-directory"), s, name, role, validity)
	return token, errors.Join(err, s.Close())
}

// cancelAs is Cancel for a client: only an admin cancels the jobs of others, which
// are those of accesses that its own does not cover.
func (c *Core) cancelAs(ctx context.Context, who model.Access, jobID string) error {
	if who.Role.Allows(model.RoleAdmin) {
		return c.Cancel(ctx, jobID)
	}
	err := c.store.CancelOwn(ctx, jobID, who.Name)
	if errors.Is(err, store.ErrNotOwner) {
		j, err := c.store.Job(ctx, jobID)
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: job %s was submitted by access %s: only that one, an access whose name covers it or an admin can cancel it", errForbidden, jobID, j.Submitter)
	}
	if err != nil {
		return fmt.Errorf("job %q: %w", jobID, err)
	}
	c.signal()
	return nil
}

// accessUsed and accessRefused only take note: the requests do not wait for a
// write.
func (c *Core) accessUsed(name string) {
	now := c.cfg.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.used[name] = now
}

func (c *Core) accessRefused(who string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refused == 0 {
		c.refusedBy = who
	} else if c.refusedBy != who {
		c.refusedBy = strangers
	}
	c.refused++
}

// noteAccesses writes what was noted, each thing once a minute at most, so that
// nobody can fill the database. With all it does not wait for the minute.
func (c *Core) noteAccesses(ctx context.Context, all bool) error {
	now := c.cfg.Now()
	due := func(last time.Time) bool { return all || now.Sub(last).Abs() >= noteEvery }
	used := map[string]time.Time{}
	refused := 0
	c.mu.Lock()
	for name, at := range c.used {
		if due(c.usedNoted[name]) {
			used[name], c.usedNoted[name] = at, now
			delete(c.used, name)
		}
	}
	who := c.refusedBy
	if c.refused > 0 && due(c.refusedNoted) {
		refused, c.refused, c.refusedNoted = c.refused, 0, now
	}
	c.mu.Unlock()
	if len(used) == 0 && refused == 0 {
		return nil
	}
	err := c.store.NoteAccesses(ctx, used, refused, who)
	if err != nil && refused > 0 { // told with the next ones
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.refused > 0 && c.refusedBy != who {
			who = strangers
		}
		c.refused, c.refusedBy = c.refused+refused, who
	}
	return err
}

// accessOf finds the access of a request. How long the lookup takes can only
// tell about the hash of the token, which does not lead back to it. The access
// is there also with an error, if the token is known.
func (h *handler) accessOf(r *http.Request) (model.Access, error) {
	token := bearer(r)
	if token == "" {
		return model.Access{}, errToken
	}
	a, err := h.store.AccessByToken(r.Context(), hash([]byte(token)))
	switch {
	case errors.Is(err, store.ErrNotFound):
		err = errToken
	case err == nil && a.State == model.AccessRevoked:
		err = errAccessRevoked
	case err == nil && a.State != model.AccessValid:
		err = errAccessExpired
	}
	return a, err
}

// clientFunc serves a route of the clients.
type clientFunc func(w http.ResponseWriter, r *http.Request, who model.Access) error

// allow lets in the accesses that have at least a role.
func (h *handler) allow(least model.Role, limit int64, serve clientFunc) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		since := h.registrations() // before the token is checked
		a, err := h.accessOf(r)
		if err == nil {
			h.accessUsed(a.Name)
			if a.Role.Allows(least) {
				err = h.visit(w, r, a, since, limit, serve)
			} else {
				err = fmt.Errorf("%w: this needs the role %s, and access %s has the role %s", errForbidden, least, a.Name, a.Role)
			}
		}
		if err != nil {
			if status, _ := classify(err); status == http.StatusUnauthorized || status == http.StatusForbidden {
				who := strangers
				if a.Name != "" {
					who = accessKey(a.Name)
				}
				h.accessRefused(who)
			}
		}
		return err
	}
}

// visit serves a request that ends if its access does.
func (h *handler) visit(w http.ResponseWriter, r *http.Request, a model.Access, since uint64, limit int64, serve clientFunc) error {
	done, err := h.open(accessKey(a.Name))
	if err != nil {
		return err
	}
	defer done()
	ctx, cancel := context.WithCancelCause(store.As(r.Context(), accessKey(a.Name)))
	defer cancel(nil)
	conn := http.NewResponseController(w) // without a network it has no deadlines
	h.known(w)
	leave, err := h.enter(a, since, func(why error) {
		cancel(why)
		_ = conn.SetReadDeadline(time.Now())                   // a body that does not come
		_ = conn.SetWriteDeadline(time.Now().Add(time.Second)) // an answer that nobody takes
	})
	if err != nil {
		return err
	}
	defer leave()
	r = r.WithContext(ctx)
	if err = h.receive(w, r, limit); err == nil {
		err = ended(ctx) // the client decides how long the body takes
	}
	if err == nil {
		err = serve(w, r, a)
	}
	why := ended(ctx)
	if errors.Is(err, store.ErrRevoked) {
		why = errAccessRevoked // the database knew first
	}
	if err != nil && why != nil {
		w.Header().Set("Connection", "close") // cut as it is, it cannot serve another request
		return why
	}
	return err
}

// ended returns why the access of a request ended, if it did.
func ended(ctx context.Context) error {
	if why := context.Cause(ctx); errors.Is(why, errAccessRevoked) || errors.Is(why, errAccessExpired) {
		return why
	}
	return nil
}
