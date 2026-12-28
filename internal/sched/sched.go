// Package sched decides which node runs a job. It is pure: no clock, network
// or database.
package sched

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// Limits are the thresholds below which a node is not given work.
type Limits struct {
	MinDisk        uint64
	MaxLoadPerCPU  float64 // heavy jobs only
	MinRAMFraction float64 // available RAM, heavy jobs only
	MaxLight       int     // light jobs a node runs at once
	ResourceWait   time.Duration
}

// DefaultLimits returns the limits of a node that configures none.
func DefaultLimits() Limits {
	return Limits{
		MinDisk:        10 << 30,
		MaxLoadPerCPU:  1.5,
		MinRAMFraction: 0.15,
		MaxLight:       2,
		ResourceWait:   model.ResourceWait,
	}
}

// For returns the limits in force for a node.
func (l Limits) For(n model.NodeLimits) Limits {
	if n.MinDiskFree != nil {
		l.MinDisk = *n.MinDiskFree
	}
	if n.MaxLoad != nil {
		l.MaxLoadPerCPU = *n.MaxLoad
	}
	if n.MinMemoryFree != nil {
		l.MinRAMFraction = *n.MinMemoryFree
	}
	return l
}

// Verdict is what to do with a job now.
type Verdict int

// Verdicts.
const (
	Assign Verdict = iota
	Wait
	Reject
)

// Decision is the outcome of Choose. Reason is shown to users and agents.
type Decision struct {
	Verdict Verdict
	NodeID  string          // set on Assign
	Class   model.WaitClass // set on Wait, and on a Reject after waiting too long
	Reason  string          // empty on Assign
}

// Choose picks a node for the job among all registered nodes. ready reports
// the nodes with an open request for work.
func Choose(job model.Job, nodes []model.Node, ready func(nodeID string) bool, now time.Time, l Limits) Decision {
	needs := job.Spec.Needs
	if needs.Location == config.LocationLocal {
		return Decision{Verdict: Reject, Reason: "this job runs only on the submitting machine"}
	}
	if job.ForcedNode != "" {
		i := slices.IndexFunc(nodes, func(n model.Node) bool { return n.ID == job.ForcedNode })
		if i < 0 {
			return Decision{Verdict: Reject, Reason: "node " + job.ForcedNode + " is not registered"}
		}
		nodes = nodes[i : i+1]
	}
	if len(nodes) == 0 {
		return Decision{Verdict: Reject, Reason: "no nodes registered"}
	}
	if why := unanswerable(needs.Tools, nodes); why != "" {
		return Decision{Verdict: Reject, Reason: why}
	}
	nodes = slices.SortedFunc(slices.Values(nodes), func(a, b model.Node) int { return cmp.Compare(a.ID, b.ID) })

	var usable []model.Node
	var reasons, others []string
	var compatible, online, busy bool
	for _, n := range nodes {
		// With many computers of other people their names would hide the useful reason.
		if job.ForcedNode == "" && !neverSeen(n) && n.Info.Limits.Refuses(job.Submitter) != "" {
			others = append(others, n.ID)
			continue
		}
		if why := incompatible(job, n.Info); why != "" && !neverSeen(n) {
			reasons = append(reasons, n.ID+": "+why)
			continue
		}
		compatible = true
		if n.Online && !n.Drained {
			online = true
			// Only a live attempt, which has a deadline, makes a node busy.
			busy = busy || n.Heavy+n.Light > 0
		}
		why := unusable(job, n, now, l)
		if why == "" && !ready(n.ID) {
			why = "not asking for work"
			// With jobs on it, it is likely full for its own limit, which only it knows.
			if jobs := n.Heavy + n.Light; jobs > 0 {
				why = "already running " + model.Count(jobs, "job") + " and not asking for more (its --max-jobs, or see the log of its agent)"
			}
		}
		if why != "" {
			reasons = append(reasons, n.ID+": "+why)
			continue
		}
		usable = append(usable, n)
	}
	if len(usable) > 0 {
		return Decision{Verdict: Assign, NodeID: slices.MinFunc(usable, preference(job)).ID}
	}

	if !compatible && len(others) > 0 {
		reasons = append(reasons, "only for others: "+strings.Join(others, ", "))
	}
	d := Decision{Verdict: Wait, Reason: strings.Join(reasons, "; ")}
	var limit time.Duration // zero: no limit
	switch {
	case !compatible:
		d.Verdict = Reject
		return d
	case busy:
		// Running jobs have a deadline, so the queue moves.
		d.Class = model.WaitBusy
	case online:
		d.Class, limit = model.WaitResources, l.ResourceWait
	default:
		d.Class, limit = model.WaitOffline, model.OfflineWait
	}
	// WaitSince measures the current class only.
	if limit > 0 && job.Wait == d.Class && now.Sub(job.WaitSince) >= limit {
		d.Verdict = Reject
	}
	return d
}

// neverSeen reports a node that is enrolled but sent no heartbeat yet, so what it
// offers is not known. The machine of a local run is online without heartbeats.
func neverSeen(n model.Node) bool { return !n.Online && n.LastSeen.IsZero() }

// incompatible returns why the node can never run the job, or "".
func incompatible(job model.Job, info model.NodeInfo) string {
	if why := info.Limits.Refuses(job.Submitter); why != "" {
		return why
	}
	needs := job.Spec.Needs
	if len(needs.OS) > 0 && !slices.ContainsFunc(needs.OS, func(os string) bool { return slices.Contains(info.OS, os) }) {
		return fmt.Sprintf("needs %s, offers %s", strings.Join(needs.OS, " or "), strings.Join(info.OS, ", "))
	}
	for _, tool := range slices.Sorted(maps.Keys(needs.Tools)) {
		want := needs.Tools[tool]
		have, ok := info.Tools[tool]
		if !ok && slices.Contains(config.Tools, tool) {
			return tool + " missing"
		}
		if !ok {
			// One not asked about yet is undetected.
			there, told := info.Commands[tool]
			if info.Commands == nil {
				return "cannot tell whether it has " + tool + ": update its agent to 0.3"
			}
			if told && !there {
				return tool + " is not in the PATH of its agent"
			}
			continue
		}
		if !satisfies(want, have) && (have != model.Unknown || !readable(want)) {
			return fmt.Sprintf("%s %s found, %s required", tool, have, want)
		}
	}
	if _, ok := info.Tools["docker"]; !ok && len(needs.Services) > 0 {
		return "docker missing, required for services"
	}
	for _, device := range needs.Devices {
		if !slices.Contains(info.Devices, device) && !slices.Contains(info.Devices, model.Unknown) {
			return device + " missing"
		}
	}
	// Only what this job asks for: the other names of the node are not its business.
	missing := slices.DeleteFunc(job.Spec.SecretNames(), func(s string) bool { return slices.Contains(info.Secrets[job.Project], s) })
	if len(missing) > 0 {
		return fmt.Sprintf("secret %s missing: add it to secrets/%s.env in the folder of Stormo there (~/.stormo by default), mode 600; the node notices within a minute",
			strings.Join(missing, ", "), job.Project)
	}
	return ""
}

// unanswerable returns why no node can say whether it has what needs.tools asks for, or
// "". A name that a node reports is a tool there, also if this version does not know it.
func unanswerable(tools map[string]string, nodes []model.Node) string {
	commands := 0
	for _, name := range slices.Sorted(maps.Keys(tools)) {
		if slices.Contains(config.Tools, name) ||
			slices.ContainsFunc(nodes, func(n model.Node) bool { _, ok := n.Info.Tools[name]; return ok }) {
			continue
		}
		if !config.ValidCommand(name) {
			return fmt.Sprintf("needs.tools: %.64q is not the name of a command: write it without its folder and options, such as psql", name)
		}
		if !satisfies(tools[name], "") {
			return fmt.Sprintf("Stormo knows no version of %s: write \"*\"", name)
		}
		commands++
	}
	if commands > config.MaxCommands {
		return fmt.Sprintf("needs.tools asks for %d commands, and %d is the most", commands, config.MaxCommands)
	}
	return ""
}

// Unanswered returns the commands that the job needs and the node has not said whether
// it has. There are none for a node that does not work for whoever sent the job, or
// whose agent cannot look: nobody learns what is on a computer that is not for them.
func Unanswered(job model.Job, nodeID string, info model.NodeInfo) []string {
	if info.Commands == nil || info.Limits.Refuses(job.Submitter) != "" || job.ForcedNode != "" && job.ForcedNode != nodeID {
		return nil
	}
	var names []string
	for _, name := range slices.Sorted(maps.Keys(job.Spec.Needs.Tools)) {
		_, tool := info.Tools[name]
		_, told := info.Commands[name]
		if !tool && !told && !slices.Contains(config.Tools, name) && config.ValidCommand(name) {
			names = append(names, name)
		}
	}
	return names
}

// undetected returns which requirement of a compatible node is not settled yet,
// or "".
func undetected(needs config.Needs, info model.NodeInfo) string {
	for _, tool := range slices.Sorted(maps.Keys(needs.Tools)) {
		have, ok := info.Tools[tool]
		if !ok && !info.Commands[tool] {
			return tool + " not looked for yet"
		}
		if !satisfies(needs.Tools[tool], have) && have == model.Unknown {
			return tool + " version not detected yet"
		}
	}
	for _, device := range needs.Devices {
		if !slices.Contains(info.Devices, device) {
			return device + " not detected yet"
		}
	}
	return ""
}

// unusable returns why a compatible node cannot take the job now, or "". Where a
// limit of the node is the reason, it names the option of the agent that changes it.
func unusable(job model.Job, n model.Node, now time.Time, l Limits) string {
	l = l.For(n.Info.Limits)
	light := job.Spec.Weight == config.WeightLight
	at, failed := job.Failed[n.ID]
	switch {
	case neverSeen(n):
		return "has never connected"
	case !n.Online:
		return "offline for " + model.Age(now.Sub(n.LastSeen))
	case n.Drained:
		return "draining"
	case !n.Info.OnAC && n.Info.Limits.Power == model.PowerRequire:
		return "on battery (to run jobs all the same start the node with --power warn)"
	case undetected(job.Spec.Needs, n.Info) != "":
		return undetected(job.Spec.Needs, n.Info)
	case failed && now.Sub(at) < model.FailedNodeDelay:
		return fmt.Sprintf("this job failed there less than %.0fs ago", model.FailedNodeDelay.Seconds())
	case light && n.Light >= l.MaxLight:
		return fmt.Sprintf("already running %d light jobs (limit %d)", n.Light, l.MaxLight)
	case !light && n.Heavy > 0:
		return "already running a heavy job"
	case len(job.Spec.Needs.Services) > 0 && !n.Info.DockerRunning:
		return "docker is not running"
	case n.Info.DiskFree < l.MinDisk:
		return fmt.Sprintf("%.1f GiB free disk (minimum %.1f GiB; to lower it start the node with --min-free-disk)", gibibytes(n.Info.DiskFree), gibibytes(l.MinDisk))
	case light:
		return ""
	}
	if limit := l.MaxLoadPerCPU * float64(n.Info.CPUs); n.Info.Load >= limit {
		return fmt.Sprintf("load %.1f on %d CPUs (limit %.1f; to lift it start the node with --max-load 1000)", n.Info.Load, n.Info.CPUs, limit)
	}
	if float64(n.Info.RAMFree) < l.MinRAMFraction*float64(n.Info.RAMBytes) {
		return fmt.Sprintf("%.1f GiB of %.1f GiB RAM available (minimum %.0f%%; to lower it start the node with --min-free-memory)",
			gibibytes(n.Info.RAMFree), gibibytes(n.Info.RAMBytes), l.MinRAMFraction*100)
	}
	return ""
}

// gibibytes rounds down, so a value under a minimum is never shown as equal to it.
func gibibytes(b uint64) float64 { return math.Floor(float64(b)/(1<<30)*10) / 10 }

// preference orders usable nodes: never failed this job, common before reserved,
// which spares the computer that somebody sits at, warm folder of the project for
// this person. Then, among the free computers that suit, the one with the fewest
// jobs, then the one with the most processors; then the least loaded, then id (the
// input is sorted by id).
func preference(job model.Job) func(a, b model.Node) int {
	folder := model.WorkspaceName(job.Project, job.Submitter)
	rank := func(n model.Node) (failed, reserved, cold int) {
		if _, ok := job.Failed[n.ID]; ok {
			failed = 1
		}
		if len(n.Info.Limits.Only) > 0 {
			reserved = 1
		}
		if !slices.Contains(n.Projects, folder) {
			cold = 1
		}
		return failed, reserved, cold
	}
	return func(a, b model.Node) int {
		af, ar, ac := rank(a)
		bf, br, bc := rank(b)
		return cmp.Or(cmp.Compare(af, bf), cmp.Compare(ar, br), cmp.Compare(ac, bc),
			cmp.Compare(a.Heavy+a.Light, b.Heavy+b.Light), cmp.Compare(b.Info.CPUs, a.Info.CPUs),
			cmp.Compare(a.Info.Load, b.Info.Load))
	}
}

// satisfies understands "*", ">=X" and a version, which every version that
// begins with its components meets: "24" is met by 24.12.0. A version with more
// than numbers, such as a pre-release, is met only by the same text. A
// requirement it cannot read, or a version without any number, satisfies nothing
// but "*".
func satisfies(want, have string) bool {
	want = strings.TrimSpace(want)
	if want == "*" || want == "" {
		return true
	}
	if len(numbers(have)) == 0 {
		return false
	}
	if bound, ok := strings.CutPrefix(want, ">="); ok {
		return readable(want) && compare(have, strings.TrimSpace(bound)) >= 0
	}
	want, have = strings.TrimPrefix(want, "v"), strings.TrimPrefix(have, "v")
	if !plain.MatchString(want) {
		return have == want
	}
	prefix, got := numbers(want), numbers(have)
	return len(got) >= len(prefix) && slices.Equal(got[:len(prefix)], prefix)
}

var plain = regexp.MustCompile(`^\d+(\.\d+)*$`)

// readable reports whether a requirement names a version that can be compared.
func readable(want string) bool {
	bound := strings.TrimPrefix(strings.TrimSpace(want), ">=")
	return len(numbers(strings.TrimSpace(bound))) > 0
}

func compare(a, b string) int {
	as, bs := numbers(a), numbers(b)
	for i := range max(len(as), len(bs)) {
		var x, y int
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		if x != y {
			return x - y
		}
	}
	return 0
}

// numbers reads the leading digits of each dot-separated component, up to the
// first component that has none.
func numbers(v string) []int {
	var out []int
	for _, part := range strings.Split(strings.TrimPrefix(v, "v"), ".") {
		end := strings.IndexFunc(part, func(r rune) bool { return r < '0' || r > '9' })
		if end < 0 {
			end = len(part)
		}
		n, err := strconv.Atoi(part[:end])
		if err != nil {
			break
		}
		out = append(out, n)
	}
	return out
}
