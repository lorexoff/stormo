// Package api holds what the CLI, the coordinator and the node agents send
// each other over HTTP.
//
// A node sends the blocks of a log in order, one at a time, each at the offset
// where the previous one ended; the same block may be sent again. A client that
// follows the log would never see a block that fills an earlier gap.
package api

import (
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// Protocol is the version of this API. Every request states it, and another one is
// refused. A change that an earlier version would misread raises it, also if the
// JSON still decodes: a field that it would drop without a word, for example.
const Protocol = 1

// Headers.
const (
	HeaderProtocol = "Stormo-Protocol"
	// HeaderAddresses is where else the coordinator can be found, with commas, on
	// its answers to an accepted token. It says where to try, never who is there.
	HeaderAddresses = "Stormo-Addresses"
	// HeaderVersion is the version of the coordinator, on the same answers. An
	// earlier one than 0.3.0 does not tell it.
	HeaderVersion = "Stormo-Version"
	// HeaderLease names the attempt that a log or a list of artifacts belongs
	// to. When it changes, a new attempt has started from the beginning.
	HeaderLease = "Stormo-Lease"
)

// SubmitRequest asks to run a job on a stored snapshot.
type SubmitRequest struct {
	Project        string     `json:"project"`
	Name           string     `json:"name"`
	SnapshotID     string     `json:"snapshot_id"`
	Setup          string     `json:"setup,omitempty"`
	ForcedNode     string     `json:"forced_node,omitempty"`
	Source         string     `json:"source,omitempty"`
	IdempotencyKey string     `json:"idempotency_key,omitempty"`
	Spec           config.Job `json:"spec"`
	Fresh          bool       `json:"fresh,omitempty"`

	// Commit is what HEAD was, "" if there is none, and Dirty whether the tree
	// differs from it. Only are the tests to repeat, instead of the whole job.
	Commit string          `json:"commit,omitempty"`
	Dirty  bool            `json:"dirty,omitempty"`
	Only   []model.Failure `json:"only,omitempty"`
}

// SubmitResponse identifies the job, which may have been there already.
type SubmitResponse struct {
	ID      string `json:"id"`
	Existed bool   `json:"existed"`
}

// SnapshotResponse names a snapshot and the contents still to upload.
type SnapshotResponse struct {
	ID      string   `json:"id"`
	Missing []string `json:"missing"`
}

// Assignment offers a job to a node, which confirms the lease to start it.
type Assignment struct {
	Lease string    `json:"lease"`
	Job   model.Job `json:"job"`
}

// HeartbeatRequest reports a node's state and the leases it has confirmed and
// not yet delivered.
type HeartbeatRequest struct {
	Info     model.NodeInfo `json:"info"`
	Held     []string       `json:"held"`
	Projects []string       `json:"projects"`
}

// Bound cleans and limits what a node sends at each heartbeat, before the
// coordinator uses or keeps any of it. It cuts rather than refuse, which would
// cost an honest node its jobs. The most are the leases: one left out is lost.
func (r *HeartbeatRequest) Bound() {
	r.Info.Bound()
	model.Clean(&r.Projects, 200, 1000)
	model.Clean(&r.Held, 64, 1000)
}

// HeartbeatResponse lists the leases the node must stop. Only repeats the list the
// node sent in its limits: a coordinator that does not know it answers without, and
// would give the node the jobs of everybody. Look are the commands that jobs in the
// queue need, for the node to say in NodeInfo.Commands whether it has them.
type HeartbeatResponse struct {
	Stop []string `json:"stop,omitempty"`
	Only []string `json:"only,omitempty"`
	Look []string `json:"look,omitempty"`
}

// JobView is a job with its attempts, oldest first. Next, Check, Hint and LogEnd
// are added by the command line, which never takes them from a coordinator.
type JobView struct {
	Job      model.Job       `json:"job"`
	Attempts []model.Attempt `json:"attempts"`
	// Comparison is there if some test failed.
	Comparison *Comparison `json:"comparison,omitempty"`
	Next       *Next       `json:"next,omitempty"`
	Check      *Check      `json:"check,omitempty"`
	// Hint is a fixed sentence of Stormo about why the job failed, LogEnd the
	// last lines of its log: data, from the code under test.
	Hint   string   `json:"hint,omitempty"`
	LogEnd []string `json:"log_end,omitempty"`
}

// JobList is the result of several jobs together, in the order they were asked for.
// Only the command line makes one: ExitCode and Next are of all of them.
type JobList struct {
	Jobs     []JobView `json:"jobs"`
	ExitCode int       `json:"exit_code"`
	// Tests is missing if a suite among the jobs does not tell its own.
	Tests *TestCount `json:"tests,omitempty"`
	Check *Check     `json:"check,omitempty"`
	Next  *Next      `json:"next,omitempty"`
}

// TestCount is a sum over several jobs.
type TestCount struct {
	Executed int `json:"executed"`
	Failed   int `json:"failed"`
	Skipped  int `json:"skipped"`
}

// Add counts the tests of a job, which may have none.
func (c *TestCount) Add(t *model.Tests) {
	if t != nil {
		c.Executed, c.Failed, c.Skipped = c.Executed+t.Executed, c.Failed+t.Failed, c.Skipped+t.Skipped
	}
}

// Comparison is with the last complete run of the same suite on Commit without
// changes, if there is one: each failure of the job is then new or known.
type Comparison struct {
	Available bool   `json:"available"`
	Commit    string `json:"commit,omitempty"`
	Base      string `json:"base,omitempty"` // id of that run, also of one that cannot be used
	New       int    `json:"new"`
	Known     int    `json:"known"`
	Unclear   int    `json:"unclear,omitempty"` // failures of tests that share their names with another
	Reason    string `json:"reason,omitempty"`  // why it is not available
	Command   string `json:"command,omitempty"` // makes such a run; only from the command line
}

// Kinds of Next.
const (
	NextFix   = "fix"   // something in the project is wrong, nearly always the code
	NextRetry = "retry" // a fault of the machines, or a result that no longer counts
	NextWait  = "wait"  // the job is not over
	NextAsk   = "ask"   // a person has to act: access, a secret, a missing node, a cancelled job, the user's configuration
	NextRun   = "run"   // the whole job has to run: only some of its tests did
	NextNone  = "none"
)

// Next is what to do after a result or an error. It holds only text of Stormo:
// names in Command are quoted for a shell.
type Next struct {
	Kind    string `json:"kind"`
	Command string `json:"command,omitempty"`
	// Text is what the next: line says before the command, after a job.
	Text string `json:"text,omitempty"`
}

// Check says whether a result holds for the code and the configuration of the
// folder it was checked in, and if not why.
type Check struct {
	Valid  bool   `json:"valid"`
	Reason string `json:"reason,omitempty"`
}

// Status summarises the coordinator. Access is the one that asks.
type Status struct {
	Access  *OwnAccess   `json:"access,omitempty"`
	Version string       `json:"version,omitempty"` // of the coordinator; missing from an earlier one
	Nodes   []model.Node `json:"nodes"`
	Queued  int          `json:"queued"`
	Running int          `json:"running"`
	Jobs    []ActiveJob  `json:"jobs"` // the queued and running ones, the last first, MaxActive at most
}

// MaxActive is how many jobs a Status lists.
const MaxActive = 20

// ActiveJob is a job that is not over.
type ActiveJob struct {
	ID string `json:"id"`
	// Submitter is the access that sent it.
	Submitter string         `json:"submitter,omitempty"`
	Project   string         `json:"project"`
	Name      string         `json:"name"`
	State     model.JobState `json:"state"`
	NodeID    string         `json:"node_id,omitempty"`
	// Why a queued job waits, as in model.Job.
	Wait       model.WaitClass `json:"wait,omitempty"`
	WaitReason string          `json:"wait_reason,omitempty"`
}

// OwnAccess is what a client may know of the access it uses, and an admin of
// another.
type OwnAccess struct {
	Name    string     `json:"name"`
	Role    model.Role `json:"role"`
	Expires time.Time  `json:"expires"` // zero: never
}

// TokenRequest asks for a new access. Without Seconds it does not expire.
type TokenRequest struct {
	Name    string     `json:"name"`
	Role    model.Role `json:"role"`
	Seconds int64      `json:"seconds,omitempty"`
}

// TokenResponse carries the access string for the client, which is never shown
// again.
type TokenResponse struct {
	Access string `json:"access"`
}

// ResumeResponse tells whether a node was drained, and whose jobs it takes, if it
// has said that yet: Only is as in model.NodeLimits. A coordinator of 0.1.0 answers
// without content.
type ResumeResponse struct {
	Drained bool     `json:"drained"`
	Seen    bool     `json:"seen"`
	Only    []string `json:"only,omitempty"`
}

// RevokeResponse tells what went with an access: the invitations of nodes, if it
// was an admin. LastAdmin is there if all the admins left expire: the last to.
// Jobs are the unfinished ones, now cancelled, and Nodes those that work only for
// names of which no access is valid any more. Others are the valid accesses of the
// same person.
type RevokeResponse struct {
	Jobs        []string   `json:"jobs"` // never null: one of 0.1.0, which cancels none, leaves it out
	Nodes       []string   `json:"nodes,omitempty"`
	Others      []string   `json:"others,omitempty"`
	Invitations int        `json:"invitations"`
	LastAdmin   *OwnAccess `json:"last_admin,omitempty"`
}

// TokenList lists the accesses, the revoked ones last.
type TokenList struct {
	Tokens []model.Access `json:"tokens"`
}

// AuditLog is a part of the audit log, oldest first. With More there are older
// rows in the time asked for: those until the time of the first event.
type AuditLog struct {
	Events []model.Event `json:"events"`
	More   bool          `json:"more"`
}

// EnrollRequest asks for a code with which a node registers itself. With Replace
// a node of the same name may exist: its token works until the code is used.
type EnrollRequest struct {
	ID      string `json:"id"`
	Replace bool   `json:"replace,omitempty"`
}

// EnrollResponse carries the access string for the node, which is never shown
// again. Its code works once and for 15 minutes.
type EnrollResponse struct {
	Access string `json:"access"`
}

// JoinRequest registers the node that a code was made for. The token itself
// stays on the node. It is the only request without a token.
type JoinRequest struct {
	Code      string `json:"code"`
	TokenHash string `json:"token_hash"` // SHA-256, in hexadecimal
}

// Error is the body of every refusal. ExitCode is what the CLI exits with.
type Error struct {
	Error    string `json:"error"`
	ExitCode int    `json:"exit_code"`
	Next     *Next  `json:"next,omitempty"` // only from the command line
}
