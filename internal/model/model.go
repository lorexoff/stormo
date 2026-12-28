// Package model holds the types and constants shared by the CLI, the
// coordinator and the node agent.
package model

import (
	"slices"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/config"
)

// Timing of the protocol between coordinator and nodes.
const (
	HeartbeatEvery  = 15 * time.Second
	LeasePeriod     = 45 * time.Second
	StartConfirm    = 30 * time.Second
	MaxAttempts     = 3                // started attempts
	DeliveryGrace   = 15 * time.Minute // beyond the job timeout
	NeverRetryGrace = 10 * time.Minute
	OfflineWait     = 2 * time.Minute
	ResourceWait    = 30 * time.Minute
	FailedNodeDelay = 30 * time.Second
	DefaultTimeout  = time.Hour
)

// Exit codes are the contract agents read to decide what to do next.
const (
	ExitOK        = 0
	ExitJobFailed = 1
	ExitInfra     = 2
	ExitNoNode    = 3
	ExitConfig    = 4
	ExitRunning   = 5
)

// JobState is where a job stands.
type JobState string

// Job states.
const (
	JobQueued      JobState = "queued"
	JobRunning     JobState = "running"
	JobSucceeded   JobState = "succeeded"
	JobFailed      JobState = "failed"
	JobInfraFailed JobState = "infra_failed"
	JobCancelled   JobState = "cancelled"
	JobNoNode      JobState = "no_node"
)

// Known reports whether s is one of the states above.
func (s JobState) Known() bool {
	switch s {
	case JobQueued, JobRunning, JobSucceeded, JobFailed, JobInfraFailed, JobCancelled, JobNoNode:
		return true
	}
	return false
}

// Final reports whether the job can no longer change state.
func (s JobState) Final() bool { return s != JobQueued && s != JobRunning }

// AttemptState is where one attempt of a job stands.
type AttemptState string

// Attempt states.
const (
	AttemptAssigned   AttemptState = "assigned"
	AttemptStarted    AttemptState = "started"
	AttemptSuspect    AttemptState = "suspect"
	AttemptSuperseded AttemptState = "superseded"
	AttemptDone       AttemptState = "done"
)

// Cause is why an attempt failed; empty on success and when it was cancelled.
type Cause string

// Causes.
const (
	CauseNone         Cause = ""
	CauseCommand      Cause = "command"
	CauseArtifacts    Cause = "artifacts"
	CauseSetup        Cause = "setup"
	CauseTimeout      Cause = "timeout"
	CauseConfig       Cause = "config"
	CauseNodeLost     Cause = "node_lost"
	CauseMemory       Cause = "memory"
	CauseDisk         Cause = "disk"
	CauseSync         Cause = "sync"
	CauseServices     Cause = "services"
	CauseTool         Cause = "tool" // a program did not start on the node
	CauseAgentStopped Cause = "agent_stopped"
	CauseCoordinator  Cause = "coordinator"
	CauseDeadline     Cause = "deadline"
)

// FailedState is the state of a job that ends without success for cause. A
// timeout does not say that the code is wrong, although it is not Infra.
func FailedState(c Cause) JobState {
	if c.Infra() || c == CauseTimeout {
		return JobInfraFailed
	}
	return JobFailed
}

// Infra reports whether the machinery failed rather than the project.
func (c Cause) Infra() bool {
	switch c {
	case CauseNodeLost, CauseMemory, CauseDisk, CauseSync, CauseServices, CauseTool,
		CauseAgentStopped, CauseCoordinator, CauseDeadline:
		return true
	}
	return false
}

// WaitClass is why a queued job is not running yet.
type WaitClass string

// Wait classes.
const (
	WaitNone      WaitClass = ""
	WaitOffline   WaitClass = "offline"
	WaitBusy      WaitClass = "busy"
	WaitResources WaitClass = "resources"
)

// Outcome is the result of a job or attempt.
type Outcome struct {
	Success  bool   `json:"success"`
	Cause    Cause  `json:"cause,omitempty"`
	ExitCode int    `json:"exit_code"`
	Stage    string `json:"stage,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// Summary is what there is to know beyond Tests: the reason, warnings, what
	// is missing. Without Tests, an older version may have written those here.
	Summary string `json:"summary,omitempty"`
	Tests   *Tests `json:"tests,omitempty"` // nil: the job has no suite, or did not get to its reports
	// Tools are the versions on the node of the tools that the job needs.
	Tools map[string]string `json:"tools,omitempty"`
	// Partial means that only some of the tests were asked for: a success is not
	// one of the job.
	Partial bool `json:"partial,omitempty"`
}

// Job is one submitted unit of work.
type Job struct {
	ID         string               `json:"id"`
	Project    string               `json:"project"`
	Name       string               `json:"name"`
	SnapshotID string               `json:"snapshot_id"`
	Key        string               `json:"key"`
	Submitter  string               `json:"submitter"`
	Source     string               `json:"source"` // worktree that submitted it
	State      JobState             `json:"state"`
	Spec       config.Job           `json:"spec"`
	Setup      string               `json:"setup"`
	Fresh      bool                 `json:"fresh"`
	ForcedNode string               `json:"forced_node"`
	Wait       WaitClass            `json:"wait"`
	WaitReason string               `json:"wait_reason"`
	WaitSince  time.Time            `json:"wait_since"`
	Outcome    Outcome              `json:"outcome"`
	NodeID     string               `json:"node_id"` // node of the current or last attempt
	Failed     map[string]time.Time `json:"failed"`  // node id -> last infrastructure failure of this job there
	Created    time.Time            `json:"created"`
	Finished   time.Time            `json:"finished"`

	Commit string    `json:"commit,omitempty"` // of the tree, if known
	Dirty  bool      `json:"dirty,omitempty"`  // the tree had changes since Commit
	Only   []Failure `json:"only,omitempty"`   // the tests to repeat, instead of all of them
}

// Attempt is one run of a job on a node.
type Attempt struct {
	Lease    string       `json:"lease"` // 32 random hex chars
	JobID    string       `json:"job_id"`
	NodeID   string       `json:"node_id"`
	Number   int          `json:"number"` // counts started attempts, 0 while assigned
	State    AttemptState `json:"state"`
	Cause    Cause        `json:"cause"`
	Assigned time.Time    `json:"assigned"`
	Started  time.Time    `json:"started"`
	Expires  time.Time    `json:"expires"`
	Deadline time.Time    `json:"deadline"`
	Ended    time.Time    `json:"ended"`
}

// Unknown is a NodeInfo.Tools version or NodeInfo.Devices entry: present or not
// could not be determined in time.
const Unknown = "unknown"

// NodeInfo is what a node reports about itself at every detection.
type NodeInfo struct {
	Version       string            `json:"version,omitempty"` // of the agent; missing from an earlier one
	OS            []string          `json:"os"`
	Arch          string            `json:"arch"`
	CPUs          int               `json:"cpus"`
	RAMBytes      uint64            `json:"ram_bytes"`
	RAMFree       uint64            `json:"ram_free"`
	DiskFree      uint64            `json:"disk_free"`
	Load          float64           `json:"load"`
	Tools         map[string]string `json:"tools"`
	Devices       []string          `json:"devices"`
	DockerRunning bool              `json:"docker_running"`
	OnAC          bool              `json:"on_ac"`
	PowerIssues   []string          `json:"power_issues"`
	// Commands tells which of those the coordinator asked about are in the PATH that
	// jobs get. Missing, and not empty, from an agent that cannot look for them.
	Commands map[string]bool `json:"commands,omitzero"`
	// Secrets are the names, never the values, of the secrets of each project.
	Secrets map[string][]string `json:"secrets,omitempty"`
	Limits  NodeLimits          `json:"limits,omitzero"`
}

// Power policies of a node, about running on battery: say nothing, say it, or
// take no job until on mains power. Without one it is PowerWarn.
const (
	PowerIgnore  = "ignore"
	PowerWarn    = "warn"
	PowerRequire = "require"
)

// NodeLimits are the thresholds a node is configured with, and for whom it works. What is missing, as
// all of it from an earlier agent, is the coordinator's default.
type NodeLimits struct {
	MinDiskFree   *uint64  `json:"min_disk_free,omitempty"`   // bytes
	MaxLoad       *float64 `json:"max_load,omitempty"`        // load per CPU, heavy jobs only
	MinMemoryFree *float64 `json:"min_memory_free,omitempty"` // fraction of the RAM, heavy jobs only
	Power         string   `json:"power,omitempty"`
	Only          []string `json:"only,omitempty"` // whose jobs it takes, see Covers; empty: everybody's, a common node
}

// Refuses returns why a node with these limits never takes the jobs of an
// access, or "".
func (l NodeLimits) Refuses(submitter string) string {
	if len(l.Only) == 0 || slices.ContainsFunc(l.Only, func(name string) bool { return Covers(name, submitter) }) {
		return ""
	}
	return "takes only the jobs of " + strings.Join(l.Only, ", ")
}

// Widens reports whether a node that goes from one list to another, as in
// NodeLimits.Only, takes jobs that it did not take before.
func Widens(from, to []string) bool {
	if len(from) == 0 {
		return false // it was everybody's
	}
	old := NodeLimits{Only: from}
	return len(to) == 0 || slices.ContainsFunc(to, func(name string) bool { return old.Refuses(name) != "" })
}

// Person is who an access belongs to: what stands before the first dot of its
// name. It gives no rights, for those see Covers.
func Person(access string) string {
	person, _, _ := strings.Cut(access, ".")
	return person
}

// Covers reports whether what is allowed to name is allowed to an access: to
// itself, and ana to ana.agent too. Not the other way round.
func Covers(name, access string) bool {
	return access == name || strings.HasPrefix(access, name+".")
}

// WorkspaceName names the folder of a project on a node, one for each person, and
// is what a node reports as ready. The jobs of the access of the data directory,
// which is all that a person alone needs, are in the folder of the project itself.
func WorkspaceName(project, submitter string) string {
	if person := Person(submitter); person != "" && person != LocalAccess {
		return project + "@" + person // no name has a @
	}
	return project
}

// Node is a machine as the coordinator sees it.
type Node struct {
	ID       string    `json:"id"`
	Info     NodeInfo  `json:"info"`
	LastSeen time.Time `json:"last_seen"`
	Online   bool      `json:"online"`
	Drained  bool      `json:"drained"`
	Heavy    int       `json:"heavy"`    // live attempts
	Light    int       `json:"light"`    // live attempts
	Projects []string  `json:"projects"` // projects with a warm workspace, most recent first
	// NoAccess are the names in Info.Limits.Only that cover no valid access, as
	// the coordinator tells in its status.
	NoAccess []string `json:"no_access,omitempty"`
	// Speed is how long it takes for the same jobs as the others, in the status.
	Speed *NodeSpeed `json:"speed,omitempty"`
}

// NodeSpeed is only told: it does not choose where a job goes.
type NodeSpeed struct {
	Times float64 `json:"times,omitempty"` // 1 for the fastest; 0 while not known
	Than  string  `json:"than,omitempty"`  // the fastest, "" for itself
	Runs  int     `json:"runs"`            // of jobs that another node ran too
}
