package services

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
)

// named is the project of a job of the owner that works in dir.
func named(t *testing.T, dir, job string) string {
	t.Helper()
	name, err := projectName(dir, job)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func TestProjectNameIsUniquePerJob(t *testing.T) {
	dir := t.TempDir()
	a, b := named(t, dir, "41"), named(t, dir, "42")
	if a == b || !strings.HasPrefix(a, "stormo-") {
		t.Fatalf("got %s %s", a, b)
	}
}

// Compose takes lowercase letters, digits, dashes and underscores. The longest
// name still has room for a service within the 63 characters of a host name.
func TestProjectNameIsValidForCompose(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("0a", 16) + "\n"
	if err := os.WriteFile(filepath.Join(dir, ".owner"), []byte(id), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(id + real))
	if got, want := named(t, dir, "41"), "stormo-"+hex.EncodeToString(sum[:])[:12]+"-41"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	local := named(t, dir, "local-1797990506616590000")
	if !regexp.MustCompile(`^stormo-[0-9a-f]{12}-local-[0-9]+$`).MatchString(local) || len(local) > 45 {
		t.Fatalf("got %s, %d characters", local, len(local))
	}
}

// One folder is one owner, however it is written, and another folder another.
func TestProjectNameHoldsItsOwner(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	link := filepath.Join(other, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if a, b := named(t, dir, "7"), named(t, link, "7"); a != b {
		t.Errorf("%s through a link is %s", a, b)
	}
	if a, b := named(t, dir, "7"), named(t, other, "7"); a == b {
		t.Errorf("two owners share %s", a)
	}
	if name, err := projectName(filepath.Join(dir, "missing"), "7"); err == nil {
		t.Errorf("a folder that is not there owns %s", name)
	}
}

func TestExpandReplacesPorts(t *testing.T) {
	r := &Running{ports: map[string]string{"postgres": "55432", "minio": "59000"}}
	got, err := r.Expand(map[string]string{
		"DATABASE_URL": "postgres://u:p@localhost:{{postgres.port}}/x",
		"S3_ENDPOINT":  "http://localhost:{{ minio.port }}",
		"TZ":           "Europe/Rome",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["DATABASE_URL"] != "postgres://u:p@localhost:55432/x" || got["S3_ENDPOINT"] != "http://localhost:59000" || got["TZ"] != "Europe/Rome" {
		t.Fatalf("got %v", got)
	}
}

func TestExpandFailsOnUnknownPlaceholder(t *testing.T) {
	r := &Running{ports: map[string]string{}}
	if _, err := r.Expand(map[string]string{"X": "{{redis.port}}"}); err == nil {
		t.Fatal("unknown placeholder accepted")
	}
}

func TestExpandFailsOnUnknownField(t *testing.T) {
	r := &Running{ports: map[string]string{"redis": "1"}}
	if _, err := r.Expand(map[string]string{"X": "{{redis.host}}"}); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestNilRunningExpandsPlainValues(t *testing.T) {
	var r *Running
	got, err := r.Expand(map[string]string{"TZ": "Europe/Rome"})
	if err != nil || got["TZ"] != "Europe/Rome" {
		t.Fatalf("got %v, %v", got, err)
	}
}

// The user can have a project called stormo-41: Compose takes the name of the folder.
func TestOrphansSelectsOnlyStormoProjects(t *testing.T) {
	const own = "stormo-0123456789ab-"
	listed := []byte(`[{"Name":"` + own + `41"},{"Name":"` + own + `42"},{"Name":"` + own + `dev"},{"Name":"` + own + `local-5"},{"Name":"` + own + `"},
		{"Name":"stormo-41"},{"Name":"stormo-local-5"},{"Name":"stormo-ba9876543210-41"},{"Name":"stormo-0123456789ab"},{"Name":"x` + own + `41"},
		{"Name":"example"},{"Name":"stormoish"},{"Name":"stormo-dev"}]`)
	got, err := orphans(listed, own, func(id string) bool { return jobID.MatchString(id) && id != "42" })
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != own+"41" {
		t.Fatalf("got %v", got)
	}
}

// Whatever removes something here asks docker only about projects of its owner.
func TestProjectsOfOthersStay(t *testing.T) {
	dir := t.TempDir()
	foreign := []string{"stormo-41", "stormo-7", "stormo-local-5", "stormo-1", named(t, t.TempDir(), "7"), named(t, t.TempDir(), "local-5")}
	job, local := named(t, dir, "7"), named(t, dir, "local-5")
	var list []string
	for _, name := range append(foreign, job, local) {
		list = append(list, `{"Name":"`+name+`"}`)
	}
	ls := "echo '[" + strings.Join(list, ",") + "]'"
	down := func(name string) string { return "/: compose -p " + name + " down -v --remove-orphans --timeout 5" }
	volumes := "/: volume ls -q --filter label=com.docker.compose.project=" + named(t, dir, "8")
	for name, test := range map[string]struct {
		do   func(ctx context.Context) error
		want []string
	}{
		"jobs that are gone": {func(ctx context.Context) error { return PruneOrphans(ctx, dir, nil) }, []string{down(job)}},
		"local runs that are gone": {func(ctx context.Context) error {
			return PruneLocal(ctx, dir, func(string) bool { return true })
		}, []string{down(local)}},
		"start and end of a job": {func(ctx context.Context) error {
			r, err := Up(ctx, dir, "8", dir, &config.Services{Compose: "x.yml"}, []string{"db"}, nil)
			if err != nil {
				return err
			}
			return r.Down(ctx)
		}, []string{down(named(t, dir, "8")), volumes, down(named(t, dir, "8"))}},
	} {
		t.Run(name, func(t *testing.T) {
			calls := recordDocker(t, map[string]string{"ls": ls})
			if err := test.do(t.Context()); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, call := range calls() {
				if strings.Contains(call, " down ") || strings.Contains(call, "volume ") {
					got = append(got, call)
				}
				for _, other := range foreign {
					if strings.Contains(call, other+" ") {
						t.Errorf("docker was asked about %s: %s", other, call)
					}
				}
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestUpWithoutServicesIsNoOp(t *testing.T) {
	r, err := Up(context.Background(), t.TempDir(), "1", t.TempDir(), &config.Services{}, nil, nil)
	if err != nil || r != nil {
		t.Fatalf("got %+v, %v", r, err)
	}
	if err := r.Down(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestParsePortsReadsLinesAndArray(t *testing.T) {
	lines := `{"Service":"redis","Publishers":[{"URL":"127.0.0.1","TargetPort":6379,"PublishedPort":55001}]}
{"Service":"minio","Publishers":[{"URL":"127.0.0.1","TargetPort":9001,"PublishedPort":55003},{"URL":"127.0.0.1","TargetPort":9000,"PublishedPort":55002}]}
`
	got, err := parsePorts([]byte(lines))
	if err != nil || got["redis"] != "55001" || got["minio"] != "55002" {
		t.Fatalf("got %v, %v", got, err)
	}
	array := `[{"Service":"redis","Publishers":[{"URL":"127.0.0.1","TargetPort":6379,"PublishedPort":55001}]}]`
	got, err = parsePorts([]byte(array))
	if err != nil || got["redis"] != "55001" {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestParsePortsRejectsPublicBinding(t *testing.T) {
	for _, url := range []string{"0.0.0.0", "::", "", "192.0.2.1"} {
		out := `{"Service":"redis","Publishers":[{"URL":"` + url + `","TargetPort":6379,"PublishedPort":55001}]}`
		if _, err := parsePorts([]byte(out)); err == nil {
			t.Fatalf("%q accepted", url)
		}
	}
}

func TestParsePortsIgnoresUnpublishedPorts(t *testing.T) {
	out := `{"Service":"redis","Publishers":[{"URL":"","TargetPort":6379,"PublishedPort":0}]}`
	got, err := parsePorts([]byte(out))
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestCheckConfigAcceptsLoopback(t *testing.T) {
	out := `{"services":{"redis":{"ports":[{"host_ip":"127.0.0.1","target":6379}]},"init":{}}}`
	if err := checkConfig([]byte(out), "stormo-1"); err != nil {
		t.Fatal(err)
	}
}

func TestCheckConfigRejectsPublicPort(t *testing.T) {
	for _, ip := range []string{"", "0.0.0.0", "192.0.2.1"} {
		out := `{"services":{"redis":{"ports":[{"host_ip":"` + ip + `","target":6379}]}}}`
		if err := checkConfig([]byte(out), "stormo-1"); err == nil {
			t.Fatalf("%q accepted", ip)
		}
	}
}

func TestCheckConfigRejectsHostNetwork(t *testing.T) {
	out := `{"services":{"redis":{"network_mode":"host"}}}`
	if err := checkConfig([]byte(out), "stormo-1"); err == nil {
		t.Fatal("host network accepted")
	}
}

func TestSettledAcceptsRunningAndCompletedOneShot(t *testing.T) {
	out := `{"Service":"minio","State":"running","Health":"","ExitCode":0}
{"Service":"postgres","State":"running","Health":"healthy","ExitCode":0}
{"Service":"bucket","State":"exited","ExitCode":0}`
	if err := settled([]byte(out)); err != nil {
		t.Fatal(err)
	}
}

func TestSettledRejectsFailedOrUnhealthy(t *testing.T) {
	for _, out := range []string{
		`{"Service":"bucket","State":"exited","ExitCode":1}`,
		`{"Service":"postgres","State":"running","Health":"unhealthy"}`,
		`{"Service":"postgres","State":"restarting"}`,
		``,
	} {
		if err := settled([]byte(out)); err == nil {
			t.Fatalf("%q accepted", out)
		}
	}
}

func TestPendingSeesStartingAndRestarting(t *testing.T) {
	for _, out := range []string{
		`{"Service":"redis","State":"running","Health":"starting"}`,
		`{"Service":"mc","State":"restarting"}`,
	} {
		if !pending([]byte(out)) {
			t.Fatalf("%s not pending", out)
		}
	}
	if pending([]byte(`{"Service":"redis","State":"running","Health":"healthy"}`)) {
		t.Fatal("healthy service pending")
	}
}

func TestCheckConfigRejectsUnexpectedNetworkMode(t *testing.T) {
	for _, mode := range []string{"host", "container:abc"} {
		if err := checkConfig([]byte(`{"services":{"a":{"network_mode":"`+mode+`"}}}`), "stormo-1"); err == nil {
			t.Fatalf("%s accepted", mode)
		}
	}
	for _, mode := range []string{"", "bridge", "none", "service:db"} {
		if err := checkConfig([]byte(`{"services":{"a":{"network_mode":"`+mode+`"}}}`), "stormo-1"); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
}

// linger starts a child that holds docker's output pipe; fakeDocker ends it.
const linger = `sleep 20 & echo $! >>"$CHILDREN"
`

// fakeDocker puts a docker first in PATH that runs script. No test here may
// reach the real one: pruning removes containers and volumes.
func fakeDocker(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	children := filepath.Join(dir, "children")
	// In the script: docker does not get the variables of the test.
	script = "#!/bin/sh\nCHILDREN='" + children + "'\n" + script
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		b, _ := os.ReadFile(children)
		for _, line := range strings.Fields(string(b)) {
			if pid, err := strconv.Atoi(line); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
}

func shortLimits(t *testing.T) {
	t.Helper()
	oldDown, oldPipes := downTimeout, pipeDelay
	downTimeout, pipeDelay = 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { downTimeout, pipeDelay = oldDown, oldPipes })
}

// within returns the error of f, or fails the test if it takes too long.
func within(t *testing.T, limit time.Duration, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("still running after %v", limit)
		return nil
	}
}

// The child keeps the output pipe open after docker itself is killed.
func TestDownGivesUpOnAHungDocker(t *testing.T) {
	fakeDocker(t, linger+"wait\n")
	shortLimits(t)
	r := &Running{project: "stormo-1", file: filepath.Join(t.TempDir(), "x.yml")}
	ctx := context.WithoutCancel(t.Context())
	if err := within(t, 5*time.Second, func() error { return r.Down(ctx) }); err == nil {
		t.Fatal("a hung docker reported success")
	}
}

// Up cleans up after a failure with the same limit.
func TestFailedUpGivesUpOnAHungDocker(t *testing.T) {
	// Only the second down hangs, the one after up.
	calls := recordDocker(t, map[string]string{
		"up":   "exit 1",
		"down": `[ -e "$CHILDREN.down" ] || { touch "$CHILDREN.down"; exit 0; }; ` + linger + "wait",
	})
	shortLimits(t)
	ctx, dir := t.Context(), t.TempDir()
	err := within(t, 5*time.Second, func() error {
		_, err := Up(ctx, dir, "1", dir, &config.Services{Compose: "x.yml"}, []string{"db"}, nil)
		return err
	})
	if err == nil {
		t.Fatal("a failed start reported success")
	}
	var got []string
	for _, call := range calls() {
		for _, command := range []string{" config ", " down ", "volume ls ", " up ", " ps "} {
			if strings.Contains(call, command) {
				got = append(got, strings.TrimSpace(command))
			}
		}
	}
	if want := []string{"config", "down", "volume ls", "up", "ps", "down"}; !slices.Equal(got, want) {
		t.Fatalf("docker commands %q, want %q", got, want)
	}
}

// A command that succeeded stays a success if a child of its keeps the pipe.
func TestLingeringChildDoesNotFailDocker(t *testing.T) {
	fakeDocker(t, linger+"echo done\n")
	shortLimits(t)
	ctx := t.Context()
	var out []byte
	err := within(t, 5*time.Second, func() (err error) {
		out, err = compose(ctx, nil, "/", "ls")
		return err
	})
	if err != nil || string(out) != "done\n" {
		t.Fatalf("got %q, %v", out, err)
	}
}

// recordDocker notes the directory, COMPOSE_FILE and arguments of every call. Each command
// does what its script says; the others succeed.
func recordDocker(t *testing.T, scripts map[string]string) (calls func() []string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "calls")
	t.Setenv("COMPOSE_FILE", "/home/user/dev.yml")
	fakeDocker(t, "CALLS='"+file+"'\n"+`echo "$PWD:$COMPOSE_FILE $*" >>"$CALLS"
case "$*" in
*" config "*) echo '`+cmp.Or(scripts["config"], "{}")+`' ;;
*" up "*) `+scripts["up"]+` ;;
*" ps "*) echo '[]' ;;
"compose ls "*) `+scripts["ls"]+` ;;
*" down "*) `+scripts["down"]+` ;;
"volume ls "*) `+scripts["volume ls"]+` ;;
"volume rm "*) `+scripts["volume rm"]+` ;;
esac
`)
	return func() []string {
		b, _ := os.ReadFile(file)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

// What an attempt that was killed left behind goes first: the job must not
// start on its database. A volume with a fixed name can be the user's own, so
// what goes is found by its owner and never by the services file.
func TestUpStartsClean(t *testing.T) {
	dir := t.TempDir()
	project := named(t, dir, "1")
	var (
		down = "/: compose -p " + project + " down -v --remove-orphans --timeout 5"
		list = "/: volume ls -q --filter label=com.docker.compose.project=" + project
		rm   = "/: volume rm " + project + "_a " + project + "_b"
	)
	left := map[string]string{"volume ls": "echo " + project + "_a; echo " + project + "_b"}
	for name, test := range map[string]struct {
		scripts map[string]string
		want    []string // between config and up
		fails   bool     // up is not reached
	}{
		"nothing left": {want: []string{down, list}},
		"volumes left": {scripts: left, want: []string{down, list, rm}},
		"down fails":   {scripts: map[string]string{"down": "exit 1"}, want: []string{down}, fails: true},
		"down hangs":   {scripts: map[string]string{"down": linger + "wait"}, want: []string{down}, fails: true},
		"ls fails":     {scripts: map[string]string{"volume ls": "echo " + project + "_a; exit 1"}, want: []string{down, list}, fails: true},
		"ls hangs":     {scripts: map[string]string{"volume ls": linger + "wait"}, want: []string{down, list}, fails: true},
		"rm fails":     {scripts: map[string]string{"volume ls": left["volume ls"], "volume rm": "exit 1"}, want: []string{down, list, rm}, fails: true},
		"rm hangs":     {scripts: map[string]string{"volume ls": left["volume ls"], "volume rm": linger + "wait"}, want: []string{down, list, rm}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			file := "services: {db: {image: postgres, volumes: ['pg:/data']}}\nvolumes: {pg: {name: dev_pgdata}}\n"
			if err := os.WriteFile(filepath.Join(dir, "x.yml"), []byte(file), 0o644); err != nil {
				t.Fatal(err)
			}
			calls := recordDocker(t, test.scripts)
			shortLimits(t)
			ctx := t.Context()
			err := within(t, 5*time.Second, func() error {
				_, err := Up(ctx, dir, "1", dir, &config.Services{Compose: "x.yml"}, []string{"db"}, nil)
				return err
			})
			if (err != nil) != test.fails {
				t.Errorf("got %v", err)
			}
			got := calls()
			if !strings.Contains(got[0], " config ") {
				t.Fatalf("first call %q", got[0])
			}
			got = got[1:]
			if !test.fails {
				if n := len(got); n < 2 || !strings.Contains(got[n-2], " up ") || !strings.Contains(got[n-1], " ps ") {
					t.Fatalf("up did not follow: %q", got)
				}
				got = got[:len(got)-2]
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("docker calls\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(test.want, "\n"))
			}
		})
	}
}

// Every way to remove something goes by the project alone, from a directory
// without a compose file that docker could pick up.
func TestRemovalsNeverReadAFile(t *testing.T) {
	dir := t.TempDir()
	left := named(t, dir, "1")
	calls := recordDocker(t, map[string]string{"ls": `echo '[{"Name":"` + left + `"}]'`})
	r := &Running{project: "stormo-2", file: filepath.Join(t.TempDir(), "x.yml")}
	if err := r.Down(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := PruneOrphans(t.Context(), dir, nil); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, call := range calls() {
		if strings.Contains(call, " down ") {
			got = append(got, call)
		}
	}
	want := []string{
		"/: compose -p stormo-2 down -v --remove-orphans --timeout 5",
		"/: compose -p " + left + " down -v --remove-orphans --timeout 5",
	}
	if !slices.Equal(got, want) {
		t.Errorf("removals %q, want %q", got, want)
	}
}

// A volume with a fixed name is shared with whoever uses that name. If a job
// creates it first, the user's stack adopts it, and a later cleanup of the job
// deletes the user's data.
func TestVolumesWithAFixedNameAreRefused(t *testing.T) {
	dir := t.TempDir()
	project := named(t, dir, "1")
	for name, test := range map[string]struct {
		volumes string
		refused string // the volume in the error
	}{
		"fixed":          {`{"pg":{"name":"dev_pgdata"}}`, "pg"},
		"of another job": {`{"pg":{"name":"` + project + `2_pg"}}`, "pg"},
		"beside others":  {`{"a":{"name":"` + project + `_a"},"pg":{"name":"x"},"z":{"name":"z","external":true}}`, "pg"},
		"not external":   {`{"pg":{"name":"dev_pgdata","external":false}}`, "pg"},
		"without a name": {`{"pg":{}}`, "pg"},
		"default":        {`{"pg":{"name":"` + project + `_pg"}}`, ""},
		"none":           {`{}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			calls := recordDocker(t, map[string]string{"config": `{"volumes":` + test.volumes + `}`})
			_, err := Up(t.Context(), dir, "1", dir, &config.Services{Compose: "x.yml"}, []string{"db"}, nil)
			got := calls()
			if test.refused == "" {
				if err != nil || len(got) != 5 { // config, down, volume ls, up, ps
					t.Fatalf("got %v after %q", err, got)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			for _, text := range []string{"volume " + test.refused + " ", config.ServicesFile, "remove name:"} {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("%q is not in %q", text, err)
				}
			}
			if len(got) != 1 || !strings.Contains(got[0], " config ") {
				t.Errorf("docker calls %q", got)
			}
		})
	}
}

func TestSharedNetworksAndVolumesAreRefused(t *testing.T) {
	for name, test := range map[string]struct{ config, want string }{
		"external volume":  {`{"volumes":{"pg":{"name":"dev_pgdata","external":true}}}`, "volume pg in stormo.services.yml is external: remove external:"},
		"external network": {`{"networks":{"lan":{"name":"dev","external":true}}}`, "network lan in stormo.services.yml is external: remove external:"},
		"macvlan":          {`{"networks":{"lan":{"name":"stormo-1_lan","driver":"macvlan"}}}`, "network lan in stormo.services.yml uses the driver macvlan: remove driver:"},
		"host":             {`{"networks":{"lan":{"driver":"host"}}}`, "network lan in stormo.services.yml uses the driver host: remove driver:"},
		"fixed volume":     {`{"volumes":{"pg":{"name":"dev_pgdata"}}}`, `volume pg in stormo.services.yml is called "dev_pgdata", which others can use too: remove name:`},
		"fixed network":    {`{"networks":{"default":{"name":"dev_default"}}}`, `network default in stormo.services.yml is called "dev_default", which others can use too: remove name:`},
		"of another job":   {`{"networks":{"default":{"name":"stormo-12_default"}}}`, `network default in stormo.services.yml is called "stormo-12_default"`},
		"bridge":           {`{"networks":{"lan":{"name":"stormo-1_lan","driver":"bridge"}}}`, ""},
		"default":          {`{"networks":{"default":{"name":"stormo-1_default","ipam":{}}}}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkConfig([]byte(test.config), "stormo-1")
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.HasPrefix(err.Error(), test.want)) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// TestMain lets the test binary stand in for docker: a shell would correct PWD
// by itself.
func TestMain(m *testing.M) {
	if file := os.Getenv("NOTE_PWD"); file != "" {
		f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			panic(err)
		}
		_, _ = f.WriteString(os.Getenv("PWD") + "\n")
		f.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A services file can use ${PWD}.
func TestDockerGetsItsDirectoryAsPWD(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	file := filepath.Join(bin, "pwd")
	for _, in := range []string{dir, "/"} {
		if _, err := compose(t.Context(), []string{"NOTE_PWD=" + file}, in, "ls"); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(file)
	if got := string(b); got != dir+"\n/\n" {
		t.Fatalf("PWD %q, want %q and /", got, dir)
	}
}
