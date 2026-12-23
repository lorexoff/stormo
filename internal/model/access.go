package model

import (
	"slices"
	"time"
)

// Role is what an access may do. Each one may also do what those before it may.
type Role string

// Roles.
const (
	RoleViewer Role = "viewer" // read the state, the jobs, their logs and artifacts
	RoleUser   Role = "user"   // run jobs, and cancel its own
	RoleAdmin  Role = "admin"  // nodes, accesses, the audit log and the jobs of others
)

var roles = []Role{RoleViewer, RoleUser, RoleAdmin}

// Valid reports whether r is one of the roles.
func (r Role) Valid() bool { return slices.Contains(roles, r) }

// Allows reports whether an access with role r may do what needs least.
func (r Role) Allows(least Role) bool {
	return r.Valid() && least.Valid() && slices.Index(roles, r) >= slices.Index(roles, least)
}

// LocalAccess is the name of the access whose token is in the data directory.
const LocalAccess = "local"

// States of an access.
const (
	AccessValid   = "valid"
	AccessExpired = "expired"
	AccessRevoked = "revoked"
)

// Access is who holds an API token. The token itself is not known to anybody
// else, and the name is never given twice.
type Access struct {
	Name     string    `json:"name"`
	Role     Role      `json:"role"`
	State    string    `json:"state"` // valid, expired or revoked
	Created  time.Time `json:"created"`
	Expires  time.Time `json:"expires"`   // zero: never
	LastUsed time.Time `json:"last_used"` // to the minute
}

// Event is a row of the audit log. It never holds a token, a code, the value of
// a secret or text of the tests.
type Event struct {
	Time    time.Time `json:"time"`
	Who     string    `json:"who"`              // access:NAME, node:NAME, coordinator, data-directory or unknown
	Action  string    `json:"action"`           // such as job.submitted
	Object  string    `json:"object,omitempty"` // job:ID, node:NAME or access:NAME
	Outcome string    `json:"outcome"`          // ok, refused, or the state of a job that is over
	Detail  string    `json:"detail,omitempty"`
	Count   int       `json:"count"` // how many times; more than 1 only for refusals and invitations taken back
}
