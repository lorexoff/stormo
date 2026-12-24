package sched

import (
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

func limits(l model.NodeLimits) func(*model.Node) {
	return func(n *model.Node) { n.Info.Limits = l }
}

func ptr[T any](v T) *T { return &v }

func TestNodeLimitsReplaceTheDefaults(t *testing.T) {
	j := job(config.Needs{})
	full := func(n *model.Node) { n.Info.DiskFree = 5 * gib }
	check(t, choose(j, node("n1", full)), wait(model.WaitResources, "n1: 5.0 GiB free disk (minimum 10.0 GiB; to lower it start the node with --min-free-disk)"))
	check(t, choose(j, node("n1", full, limits(model.NodeLimits{MinDiskFree: ptr[uint64](2 * gib)}))), assign("n1"))
	check(t, choose(j, node("n1", limits(model.NodeLimits{MinDiskFree: ptr[uint64](200 * gib)}))),
		wait(model.WaitResources, "n1: 100.0 GiB free disk (minimum 200.0 GiB; to lower it start the node with --min-free-disk)"))

	busy := func(n *model.Node) { n.Info.Load = 30 }
	check(t, choose(j, node("n1", busy, limits(model.NodeLimits{MaxLoad: ptr(4.0)}))), assign("n1"))
	check(t, choose(j, node("n1", busy, limits(model.NodeLimits{MaxLoad: ptr(2.0)}))),
		wait(model.WaitResources, "n1: load 30.0 on 10 CPUs (limit 20.0; to lift it start the node with --max-load 1000)"))

	check(t, choose(j, node("n1", limits(model.NodeLimits{MinMemoryFree: ptr(0.75)}))),
		wait(model.WaitResources, "n1: 8.0 GiB of 16.0 GiB RAM available (minimum 75%; to lower it start the node with --min-free-memory)"))
	low := func(n *model.Node) { n.Info.RAMFree = gib }
	check(t, choose(j, node("n1", low, limits(model.NodeLimits{MinMemoryFree: ptr(0.0)}))), assign("n1"))
}

// An agent that sends no power policy warns: it gets jobs on battery too.
func TestPowerPolicy(t *testing.T) {
	onBattery := func(policy string) func(*model.Node) {
		return func(n *model.Node) { n.Info.OnAC, n.Info.Limits.Power = false, policy }
	}
	for _, policy := range []string{"", model.PowerWarn, model.PowerIgnore} {
		check(t, choose(job(config.Needs{}), node("n1", onBattery(policy))), assign("n1"))
	}
	for _, j := range []model.Job{job(config.Needs{}), lightJob()} {
		check(t, choose(j, node("n1", onBattery(model.PowerRequire))),
			wait(model.WaitResources, "n1: on battery (to run jobs all the same start the node with --power warn)"))
	}
	check(t, choose(job(config.Needs{}), node("n1", func(n *model.Node) { n.Info.OnAC, n.Info.Limits.Power = true, model.PowerRequire })), assign("n1"))
}

// With minimums of 0 nothing that was read, or could not be, keeps jobs away;
// with the defaults a disk that cannot be read does, and says so.
func TestNoMinimum(t *testing.T) {
	unread := func(n *model.Node) { n.Info.DiskFree, n.Info.RAMFree = 0, 0 }
	check(t, choose(job(config.Needs{}), node("n1", unread)), wait(model.WaitResources, "n1: 0.0 GiB free disk (minimum 10.0 GiB; to lower it start the node with --min-free-disk)"))
	none := limits(model.NodeLimits{MinDiskFree: ptr[uint64](0), MinMemoryFree: ptr(0.0), MaxLoad: ptr(1000.0)})
	check(t, choose(job(config.Needs{}), node("n1", unread, loaded, none)), assign("n1"))
}

// Two people share the queue and the common nodes, but not their own computers.
func TestNodeForSomeAccesses(t *testing.T) {
	of := func(submitter string) model.Job {
		j := job(config.Needs{})
		j.Submitter = submitter
		return j
	}
	anas := node("ana-mac", limits(model.NodeLimits{Only: []string{"ana"}}))
	bobs := node("bob-pc", limits(model.NodeLimits{Only: []string{"bob", "carl"}}))
	common := func(n *model.Node) { n.Heavy = 1 }

	check(t, choose(of("ana"), anas, bobs), assign("ana-mac"))
	check(t, choose(of("bob"), anas, bobs), assign("bob-pc"))
	check(t, choose(of("carl"), anas, bobs), assign("bob-pc"))
	// A common one spares the computer somebody sits at, even if that one is warm and idle.
	warm := node("ana-mac", limits(model.NodeLimits{Only: []string{"ana"}}), func(n *model.Node) { n.Projects = []string{"example@ana"}; n.Info.Load = 0 })
	check(t, choose(of("ana"), warm, node("common")), assign("common"))
	check(t, choose(of("ana"), warm, node("common", common)), assign("ana-mac"))
	check(t, choose(failed(of("ana"), "common", time.Hour), warm, node("common")), assign("ana-mac"))
	check(t, choose(of("eve"), anas, node("common")), assign("common"))
	// Nobody else waits for them: with no other node the job is refused.
	check(t, choose(of("eve"), anas, bobs), reject(model.WaitNone, "only for others: ana-mac, bob-pc"))
	linux := of("eve")
	linux.Spec.Needs.OS = []string{"linux"}
	check(t, choose(linux, anas, node("common"), bobs), reject(model.WaitNone, "common: needs linux, offers macos; only for others: ana-mac, bob-pc"))
	forced := of("bob")
	forced.ForcedNode = "ana-mac"
	check(t, choose(forced, anas, bobs), reject(model.WaitNone, "ana-mac: takes only the jobs of ana"))
	// While the common one is busy the job waits for that one, and hears of no other.
	check(t, choose(of("eve"), anas, node("common", common)),
		wait(model.WaitBusy, "common: already running a heavy job"))
}
