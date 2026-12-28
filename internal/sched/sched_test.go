package sched

import (
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

const gib = 1 << 30

var now = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func node(id string, mut ...func(*model.Node)) model.Node {
	n := model.Node{ID: id, Online: true, LastSeen: now, Info: model.NodeInfo{
		OS:            []string{"macos"},
		CPUs:          10,
		RAMBytes:      16 * gib,
		RAMFree:       8 * gib,
		DiskFree:      100 * gib,
		Load:          1,
		Tools:         map[string]string{"node": "24.22.0", "pnpm": "10.30.3", "docker": "29.8.2"},
		Devices:       []string{"ios-simulator"},
		DockerRunning: true,
	}}
	for _, m := range mut {
		m(&n)
	}
	return n
}

func job(needs config.Needs) model.Job {
	return model.Job{Project: "example", Spec: config.Job{Weight: config.WeightHeavy, Needs: needs}}
}

func lightJob() model.Job {
	j := job(config.Needs{})
	j.Spec.Weight = config.WeightLight
	return j
}

func choose(j model.Job, nodes ...model.Node) Decision {
	return Choose(j, nodes, func(string) bool { return true }, now, DefaultLimits())
}

func check(t *testing.T, got, want Decision) {
	t.Helper()
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func assign(id string) Decision { return Decision{Verdict: Assign, NodeID: id} }

func wait(class model.WaitClass, reason string) Decision {
	return Decision{Verdict: Wait, Class: class, Reason: reason}
}

func reject(class model.WaitClass, reason string) Decision {
	return Decision{Verdict: Reject, Class: class, Reason: reason}
}

func loaded(n *model.Node)  { n.Info.Load = 209 }
func offline(n *model.Node) { n.Online = false }
func heavy(n *model.Node)   { n.Heavy = 1 }

func failed(j model.Job, id string, ago time.Duration) model.Job {
	j.Failed = map[string]time.Time{id: now.Add(-ago)}
	return j
}

func TestDefaultLimits(t *testing.T) {
	want := Limits{MinDisk: 10 * gib, MaxLoadPerCPU: 1.5, MinRAMFraction: 0.15, MaxLight: 2, ResourceWait: 30 * time.Minute}
	if got := DefaultLimits(); got != want {
		t.Fatalf("got %+v", got)
	}
}

func TestIncompatibleNode(t *testing.T) {
	for _, c := range []struct {
		needs config.Needs
		want  string
	}{
		{config.Needs{OS: []string{"linux"}}, "n1: needs linux, offers macos"},
		{config.Needs{Tools: map[string]string{"flutter": "*"}}, "n1: flutter missing"},
		{config.Needs{Tools: map[string]string{"zig": "*", "flutter": "*"}}, "n1: flutter missing"},
		{config.Needs{Tools: map[string]string{"node": ">=25"}}, "n1: node 24.22.0 found, >=25 required"},
		{config.Needs{Tools: map[string]string{"pnpm": "10.30.2"}}, "n1: pnpm 10.30.3 found, 10.30.2 required"},
		{config.Needs{Tools: map[string]string{"node": ">= 25"}}, "n1: node 24.22.0 found, >= 25 required"},
		{config.Needs{Tools: map[string]string{"node": ">="}}, "n1: node 24.22.0 found, >= required"},
		{config.Needs{Tools: map[string]string{"node": ">=latest"}}, "n1: node 24.22.0 found, >=latest required"},
		{config.Needs{Devices: []string{"android-emulator"}}, "n1: android-emulator missing"},
	} {
		check(t, choose(job(c.needs), node("n1")), reject("", c.want))
	}
}

func TestMatchingVersions(t *testing.T) {
	needs := config.Needs{
		OS:    []string{"linux", "macos"},
		Tools: map[string]string{"node": ">=24", "pnpm": "v10.30.3", "docker": "*"},
	}
	check(t, choose(job(needs), node("n1")), assign("n1"))

	for _, c := range []struct {
		want, have string
		ok         bool
	}{
		{">= 25", "25.0.0", true},
		{" >=25 ", "25.0.0", true},
		{" 25.0.0 ", "25.0.0", true},
		{">=24.22.0", "24.22.0", true},
		{">=1.24", "1.24rc1", true},
		{">=1.24.1", "1.24rc1", false},
		{"*", "unknown", true},
		{"unknown", "unknown", false},
	} {
		n := node("n1", func(n *model.Node) { n.Info.Tools["go"] = c.have })
		want := assign("n1")
		if !c.ok {
			want = reject("", "n1: go "+c.have+" found, "+c.want+" required")
		}
		check(t, choose(job(config.Needs{Tools: map[string]string{"go": c.want}}), n), want)
	}
}

// A version or device the node could not determine is neither a match nor a
// refusal.
func TestUnknownToolAndDevice(t *testing.T) {
	slow := node("n1", func(n *model.Node) {
		n.Info.Tools["flutter"] = model.Unknown
		n.Info.Devices = []string{model.Unknown}
	})
	good := node("n2", func(n *model.Node) { n.Info.Tools["flutter"] = "3.47.7" })

	for _, want := range []string{"", "*"} {
		check(t, choose(job(config.Needs{Tools: map[string]string{"flutter": want}}), slow), assign("n1"))
	}
	for _, c := range []struct {
		needs  config.Needs
		reason string
	}{
		{config.Needs{Tools: map[string]string{"flutter": ">=3.40"}}, "n1: flutter version not detected yet"},
		{config.Needs{Tools: map[string]string{"flutter": ">=0"}}, "n1: flutter version not detected yet"},
		{config.Needs{Tools: map[string]string{"flutter": "3.47.7"}}, "n1: flutter version not detected yet"},
		{config.Needs{Devices: []string{"ios-simulator"}}, "n1: ios-simulator not detected yet"},
	} {
		j := job(c.needs)
		check(t, choose(j, slow), wait(model.WaitResources, c.reason))
		j.Wait, j.WaitSince = model.WaitResources, now.Add(-30*time.Minute)
		check(t, choose(j, slow), reject(model.WaitResources, c.reason))
		check(t, choose(job(c.needs), slow, good), assign("n2"))
	}

	check(t, choose(job(config.Needs{Tools: map[string]string{"flutter": ">=latest"}}), slow),
		reject("", "n1: flutter unknown found, >=latest required"))
	slow.Info.Commands = map[string]bool{"zig": false}
	check(t, choose(job(config.Needs{Tools: map[string]string{"flutter": "*", "zig": "*"}}), slow),
		reject("", "n1: zig is not in the PATH of its agent"))
	check(t, choose(job(config.Needs{Devices: []string{"ios-simulator"}}), node("n1", func(n *model.Node) { n.Info.Devices = nil })),
		reject("", "n1: ios-simulator missing"))
}

func TestOverloadedNodeTakesOnlyLightJobs(t *testing.T) {
	n := node("n1", loaded)
	check(t, choose(job(config.Needs{}), n), wait(model.WaitResources, "n1: load 209.0 on 10 CPUs (limit 15.0; to lift it start the node with --max-load 1000)"))
	check(t, choose(lightJob(), n), assign("n1"))
}

func TestLowResources(t *testing.T) {
	disk := node("n1", func(n *model.Node) { n.Info.DiskFree = 9 * gib })
	want := wait(model.WaitResources, "n1: 9.0 GiB free disk (minimum 10.0 GiB; to lower it start the node with --min-free-disk)")
	check(t, choose(job(config.Needs{}), disk), want)
	check(t, choose(lightJob(), disk), want)

	// Just under the minimum must not be shown as the minimum.
	disk.Info.DiskFree = 10*gib - 1
	check(t, choose(job(config.Needs{}), disk), wait(model.WaitResources, "n1: 9.9 GiB free disk (minimum 10.0 GiB; to lower it start the node with --min-free-disk)"))

	ram := node("n1", func(n *model.Node) { n.Info.RAMFree = 2 * gib })
	check(t, choose(job(config.Needs{}), ram), wait(model.WaitResources, "n1: 2.0 GiB of 16.0 GiB RAM available (minimum 15%; to lower it start the node with --min-free-memory)"))
	check(t, choose(lightJob(), ram), assign("n1"))
}

func TestResourcesAtTheThreshold(t *testing.T) {
	for _, c := range []struct {
		mut  func(*model.Node)
		want Decision
	}{
		{
			func(n *model.Node) { n.Info.Load = 15 },
			wait(model.WaitResources, "n1: load 15.0 on 10 CPUs (limit 15.0; to lift it start the node with --max-load 1000)"),
		},
		{func(n *model.Node) { n.Info.DiskFree = 10 * gib }, assign("n1")},
		{func(n *model.Node) { n.Info.RAMBytes, n.Info.RAMFree = 20*gib, 3*gib }, assign("n1")},
	} {
		check(t, choose(job(config.Needs{}), node("n1", c.mut)), c.want)
	}
}

func TestDocker(t *testing.T) {
	needs := config.Needs{Services: []string{"postgres"}}
	stopped := node("n1", func(n *model.Node) { n.Info.DockerRunning = false })
	check(t, choose(job(needs), stopped), wait(model.WaitResources, "n1: docker is not running"))
	check(t, choose(job(config.Needs{}), stopped), assign("n1"))

	absent := node("n1", func(n *model.Node) {
		delete(n.Info.Tools, "docker")
		n.Info.DockerRunning = false
	})
	check(t, choose(job(needs), absent), reject("", "n1: docker missing, required for services"))
}

// A node the job failed on is the last choice, not a forbidden one.
func TestFailedNodeIsTheLastChoice(t *testing.T) {
	recent := failed(job(config.Needs{}), "n1", 29*time.Second)
	check(t, choose(recent, node("n2", loaded), node("n1")), wait(model.WaitResources,
		"n1: this job failed there less than 30s ago; n2: load 209.0 on 10 CPUs (limit 15.0; to lift it start the node with --max-load 1000)"))

	old := failed(job(config.Needs{}), "n1", 30*time.Second)
	check(t, choose(old, node("n1"), node("n2", loaded)), assign("n1"))

	check(t, choose(recent, node("n1"), node("n2")), assign("n2"))
	busier := node("n2", func(n *model.Node) { n.Info.Load = 9 })
	check(t, choose(old, node("n1"), busier), assign("n2"))
}

func TestPreference(t *testing.T) {
	warm := node("n2", func(n *model.Node) { n.Projects = []string{"other", "example"}; n.Info.Load = 9 })
	check(t, choose(job(config.Needs{}), node("n1"), warm), assign("n2"))

	// Warm is the folder of the person, whichever access sends the job.
	anas := job(config.Needs{})
	anas.Submitter = "ana.agent"
	ready := node("n3", func(n *model.Node) { n.Projects = []string{"example@ana"}; n.Info.Load = 9 })
	check(t, choose(anas, node("n1"), warm, ready), assign("n3"))

	// More processors come before less load: 4 on 40 beats 2 on 10.
	small := node("n1", func(n *model.Node) { n.Info.Load = 2 })
	big := node("n2", func(n *model.Node) { n.Info.Load = 4; n.Info.CPUs = 40 })
	check(t, choose(job(config.Needs{}), small, big), assign("n2"))

	check(t, choose(job(config.Needs{}), node("n2"), node("n1")), assign("n1"))

	// A node where the job never failed comes before a warm one where it did.
	old := failed(job(config.Needs{}), "n2", time.Hour)
	check(t, choose(old, node("n1"), warm), assign("n1"))

	// Fewest jobs, then most processors, then least load: with the ids in either order.
	sized := func(id string, cpus int, load float64, mut ...func(*model.Node)) model.Node {
		return node(id, append(mut, func(n *model.Node) { n.Info.CPUs, n.Info.Load = cpus, load })...)
	}
	light := func(n *model.Node) { n.Light = 1 }
	for _, id := range [][2]string{{"n1", "n2"}, {"n2", "n1"}} {
		a, b := id[0], id[1]
		both := func(j model.Job, x, y model.Node, want string) {
			t.Helper()
			check(t, choose(j, x, y), assign(want))
		}
		both(job(config.Needs{}), sized(a, 8, 0), sized(b, 12, 0.09), b)
		both(job(config.Needs{}), sized(a, 8, 0), sized(b, 12, 4), b)
		both(job(config.Needs{}), sized(a, 8, 0), sized(b, 12, 0, light), a)
		both(lightJob(), sized(a, 8, 0), sized(b, 12, 0, light), a)
		both(job(config.Needs{}), sized(a, 8, 2), sized(b, 8, 1), b)
		both(job(config.Needs{}), sized(a, 8, 1), sized(b, 8, 1), "n1")
	}

	// Warm and common still come before the jobs and the processors.
	loadedWarm := sized("n2", 8, 0, light, func(n *model.Node) { n.Projects = []string{"example"} })
	check(t, choose(job(config.Needs{}), sized("n1", 12, 0), loadedWarm), assign("n2"))
	anas = job(config.Needs{})
	anas.Submitter = "ana"
	reserved := sized("n1", 12, 0, func(n *model.Node) { n.Info.Limits.Only = []string{"ana"} })
	check(t, choose(anas, reserved, sized("n2", 8, 0, light)), assign("n2"))
}

// What a node offers is not known before its first heartbeat, so it is offline
// and not incompatible.
func TestNodeNeverSeenIsOffline(t *testing.T) {
	enrolled := model.Node{ID: "n1"}
	for _, needs := range []config.Needs{
		{},
		{OS: []string{"macos"}},
		{Tools: map[string]string{"node": ">=24"}},
		{Services: []string{"postgres"}},
		{Devices: []string{"ios-simulator"}},
	} {
		j := job(needs)
		check(t, choose(j, enrolled), wait(model.WaitOffline, "n1: has never connected"))
		check(t, choose(j, enrolled, node("n2")), assign("n2"))
		j.Wait, j.WaitSince = model.WaitOffline, now.Add(-2*time.Minute)
		check(t, choose(j, enrolled), reject(model.WaitOffline, "n1: has never connected"))
	}
	check(t, choose(job(config.Needs{OS: []string{"linux"}}), enrolled, node("n2")),
		wait(model.WaitOffline, "n1: has never connected; n2: needs linux, offers macos"))

	here := node("n1", func(n *model.Node) { n.LastSeen = time.Time{} }) // a local run
	check(t, choose(job(config.Needs{}), here), assign("n1"))
	check(t, choose(job(config.Needs{OS: []string{"linux"}}), here), reject("", "n1: needs linux, offers macos"))
}

func TestCapacity(t *testing.T) {
	n := node("n1", heavy)
	check(t, choose(job(config.Needs{}), n), wait(model.WaitBusy, "n1: already running a heavy job"))
	check(t, choose(lightJob(), n), assign("n1"))
	n.Light = 2
	check(t, choose(lightJob(), n), wait(model.WaitBusy, "n1: already running 2 light jobs (limit 2)"))
	check(t, choose(job(config.Needs{}), node("n1", heavy), node("n2")), assign("n2"))
}

// An idle node that is not asking for work must not hold a job forever.
func TestIdleNodeNotAskingIsUnusable(t *testing.T) {
	silent := func(string) bool { return false }
	choose := func(j model.Job, n model.Node) Decision {
		return Choose(j, []model.Node{n}, silent, now, DefaultLimits())
	}
	j := job(config.Needs{})
	check(t, choose(j, node("n1")), wait(model.WaitResources, "n1: not asking for work"))

	j.Wait = model.WaitResources
	j.WaitSince = now.Add(-30 * time.Minute)
	check(t, choose(j, node("n1")), reject(model.WaitResources, "n1: not asking for work"))

	j.Wait = model.WaitBusy
	j.WaitSince = now.Add(-3 * time.Hour)
	check(t, choose(j, node("n1", heavy)), wait(model.WaitBusy, "n1: already running a heavy job"))
	light := lightJob()
	light.Wait, light.WaitSince = j.Wait, j.WaitSince
	// A node with a job that does not ask: its limit, or what its agent logs.
	check(t, choose(light, node("n1", heavy)), wait(model.WaitBusy, "n1: already running 1 job and not asking for more (its --max-jobs, or see the log of its agent)"))
	two := node("n1", heavy, func(n *model.Node) { n.Light = 1 })
	check(t, choose(light, two), wait(model.WaitBusy, "n1: already running 2 jobs and not asking for more (its --max-jobs, or see the log of its agent)"))
}

func TestBusyWinsOverResources(t *testing.T) {
	check(t, choose(job(config.Needs{}), node("n2", heavy), node("n1", loaded), node("n3", offline)),
		wait(model.WaitBusy, "n1: load 209.0 on 10 CPUs (limit 15.0; to lift it start the node with --max-load 1000); n2: already running a heavy job; n3: offline for less than a minute"))
}

func TestOfflineAndDrainedWait(t *testing.T) {
	drained := node("n2", func(n *model.Node) { n.Drained = true; n.Heavy = 1 })
	nodes := []model.Node{node("n1", offline, heavy), drained}
	reason := "n1: offline for less than a minute; n2: draining"
	j := job(config.Needs{})
	check(t, choose(j, nodes...), wait(model.WaitOffline, reason))

	j.Wait = model.WaitOffline
	j.WaitSince = now.Add(-(time.Minute + 59*time.Second))
	check(t, choose(j, nodes...), wait(model.WaitOffline, reason))
	j.WaitSince = now.Add(-2 * time.Minute)
	check(t, choose(j, nodes...), reject(model.WaitOffline, reason))
}

func TestResourceWait(t *testing.T) {
	n := node("n1", loaded)
	reason := "n1: load 209.0 on 10 CPUs (limit 15.0; to lift it start the node with --max-load 1000)"
	j := job(config.Needs{})
	j.Wait = model.WaitResources
	j.WaitSince = now.Add(-30*time.Minute + time.Second)
	check(t, choose(j, n), wait(model.WaitResources, reason))
	j.WaitSince = now.Add(-30 * time.Minute)
	check(t, choose(j, n), reject(model.WaitResources, reason))
}

func TestBusyNeverExpires(t *testing.T) {
	j := job(config.Needs{})
	j.Wait = model.WaitBusy
	j.WaitSince = now.Add(-3 * time.Hour)
	check(t, choose(j, node("n1", heavy)), wait(model.WaitBusy, "n1: already running a heavy job"))
}

// A wait measured in another class does not count: after resources, busy and
// resources again, the count starts over.
func TestWaitClassChangeRestartsCount(t *testing.T) {
	j := job(config.Needs{})
	j.Wait = model.WaitResources
	j.WaitSince = now.Add(-29 * time.Minute)
	check(t, choose(j, node("n1", heavy)), wait(model.WaitBusy, "n1: already running a heavy job"))

	j.Wait = model.WaitBusy
	j.WaitSince = now.Add(-time.Hour)
	reason := "n1: load 209.0 on 10 CPUs (limit 15.0; to lift it start the node with --max-load 1000)"
	check(t, choose(j, node("n1", loaded)), wait(model.WaitResources, reason))
}

func TestForcedNode(t *testing.T) {
	j := job(config.Needs{})
	j.ForcedNode = "n2"
	check(t, choose(j, node("n1"), node("n2")), assign("n2"))
	check(t, choose(j, node("n1"), node("n2", heavy)), wait(model.WaitBusy, "n2: already running a heavy job"))
	j.ForcedNode = "x"
	check(t, choose(j, node("n1")), reject("", "node x is not registered"))
}

func TestNeverLeavesSubmittingMachine(t *testing.T) {
	j := job(config.Needs{Location: config.LocationLocal})
	want := reject("", "this job runs only on the submitting machine")
	check(t, choose(j, node("n1")), want)
	j.ForcedNode = "n1"
	check(t, choose(j, node("n1")), want)
}

func TestImpossibleRequirementListsEveryNode(t *testing.T) {
	linux := node("n1", func(n *model.Node) { n.Info.OS = []string{"linux"} })
	nodes := []model.Node{node("n2", offline), linux}
	check(t, choose(job(config.Needs{OS: []string{"windows"}}), nodes...),
		reject("", "n1: needs windows, offers linux; n2: needs windows, offers macos"))
	if nodes[0].ID != "n2" {
		t.Error("Choose reordered the caller's nodes")
	}
}

func TestWithoutNodes(t *testing.T) {
	check(t, choose(job(config.Needs{})), reject("", "no nodes registered"))
}

func TestMissingSecret(t *testing.T) {
	has := func(project string, names ...string) func(*model.Node) {
		return func(n *model.Node) {
			if n.Info.Secrets == nil {
				n.Info.Secrets = map[string][]string{}
			}
			n.Info.Secrets[project] = names
		}
	}
	const where = " missing: add it to secrets/example.env in the folder of Stormo there (~/.stormo by default), mode 600; the node notices within a minute"
	j := job(config.Needs{})
	j.Spec.Secrets, j.Spec.SetupSecrets, j.Spec.ProjectSetupSecrets = []string{"KEY"}, []string{"KEY"}, []string{"NPM_TOKEN"}
	check(t, choose(j, node("n1"), node("n2", has("example", "KEY", "NPM_TOKEN"))), assign("n2"))
	check(t, choose(j, node("n1", has("example", "KEY"))), reject("", "n1: secret NPM_TOKEN"+where))
	check(t, choose(j, node("n1", has("example", "NPM_TOKEN"), offline)), reject("", "n1: secret KEY"+where))
	// Neither the value of another project nor its names.
	check(t, choose(j, node("n1", has("other", "KEY", "OTHER_KEY"))), reject("", "n1: secret KEY, NPM_TOKEN"+where))
}

// A version without >= is met by every version that begins with its components.
func TestVersionByComponents(t *testing.T) {
	for _, c := range []struct {
		want, have string
		ok         bool
	}{
		{"24", "24.12.0", true}, {"24", "24", true}, {"v24", "24.12.0", true}, {"24", "v24.12.0", true},
		{"24.12", "24.12.0", true}, {"24.12", "24.12.3", true}, {"24.12", "24.13.0", false},
		{"24.12.0", "24.12.0", true}, {"24.12.0", "24.12.1", false}, {"24.12.0", "24.12", false},
		{"2", "24.0.0", false}, {"24", "2.4.0", false}, {"24", "25.0.0", false},
		{"1.24rc1", "1.24rc1", true}, {"1.24rc1", "1.24rc2", false}, {"1.24rc1", "1.24.5", false}, {"1.0.0-beta.2", "1.0.0", false},
	} {
		if got := satisfies(c.want, c.have); got != c.ok {
			t.Errorf("%q by %q: %v", c.want, c.have, got)
		}
	}
}
