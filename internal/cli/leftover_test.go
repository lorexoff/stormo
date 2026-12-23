package cli

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
)

// A local run that was killed leaves its containers, and the next
// one removes them. Those of a run that is alive stay, as those of the user, of an
// agent and of another home of Stormo.
func TestServicesOfKilledLocalRunsAreRemoved(t *testing.T) {
	const mark = "PROJECT-" // where the name of a run of this home goes
	for name, c := range map[string]struct{ down, notice string }{
		"removed":     {":", ""},
		"not removed": {"echo daemon gone >&2; exit 1", "docker compose -p " + mark + "local-1 down"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLocal(t)
			write(t, l.runs("local-1", "lock"), "", 0o600) // killed: nobody holds it
			write(t, l.runs("local-2", "lock"), "", 0o600)
			unlock, err := platform.TryLock(l.runs("local-2", "lock"))
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			work := filepath.Join(l.app.Home, "local-work")
			if err := os.Mkdir(work, 0o700); err != nil {
				t.Fatal(err)
			}
			own := ownProject(t, work, "")
			c.notice = strings.ReplaceAll(c.notice, mark, own)
			bin := t.TempDir()
			calls := filepath.Join(bin, "calls")
			write(t, filepath.Join(bin, "docker"), `#!/bin/sh
echo "$PWD: $*" >>'`+calls+`'
case "$*" in
"compose ls "*) echo '`+strings.ReplaceAll(`[{"Name":"PROJECT-local-1"},{"Name":"PROJECT-local-2"},{"Name":"PROJECT-local-3"},{"Name":"PROJECT-local-x"},{"Name":"PROJECT-1"},`, mark, own)+`
	{"Name":"stormo-local-1"},{"Name":"stormo-local-5"},{"Name":"stormo-1"},{"Name":"stormo-7"},{"Name":"local-1"},{"Name":"`+ownProject(t, t.TempDir(), "local-1")+`"}]' ;;
*" down "*) `+c.down+` ;;
esac
`, 0o700)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			l.want(model.ExitOK, "run", "sign")
			b, _ := os.ReadFile(calls)
			want := "/: compose ls -a --format json\n/: compose -p " + own + "local-1 down -v --remove-orphans --timeout 5\n"
			if string(b) != want {
				t.Errorf("docker calls\n%swant\n%s", b, want)
			}
			if c.notice == "" && strings.Contains(l.errs.String(), "docker") || !strings.Contains(l.errs.String(), c.notice) {
				t.Errorf("stderr %q", l.errs)
			}
		})
	}
}

// What a local run starts and removes is its own, whatever the names of the others.
func TestLocalRunLeavesTheProjectsOfOthers(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	work := filepath.Join(l.app.Home, "local-work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
echo "$*" >>'`+calls+`'
case "$*" in
"compose ls "*) echo '[{"Name":"stormo-41"},{"Name":"stormo-7"},{"Name":"stormo-local-5"},{"Name":"`+ownProject(t, t.TempDir(), "7")+`"}]' ;;
*" config "*) echo '{}' ;;
*" ps "*) echo '{"Service":"postgres","State":"running","Publishers":[{"URL":"127.0.0.1","TargetPort":5432,"PublishedPort":55001}]}' ;;
esac
`, 0o700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	l.want(model.ExitOK, "run", "with-db", "--allow-local-services")
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	own, removed := ownProject(t, work, "local-"), 0
	for call := range strings.Lines(string(b)) {
		if strings.Contains(call, " down ") {
			removed++
		}
		if call != "compose ls -a --format json\n" && !strings.HasPrefix(call, "compose -p "+own) &&
			!strings.HasPrefix(call, "volume ls -q --filter label=com.docker.compose.project="+own) {
			t.Errorf("not about the run: %s", call)
		}
	}
	if removed != 2 { // before the job and after it
		t.Errorf("%d removals in\n%s", removed, b)
	}
}

// ownProject is the Compose project of a run that works in a folder of root. If root
// has no owner yet, it gets one.
func ownProject(t *testing.T, root, run string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, ".owner")
	if _, err := os.Stat(file); err != nil {
		write(t, file, fmt.Sprintf("%x\n", sha256.Sum256([]byte(rand.Text())))[:32]+"\n", 0o600)
	}
	return fmt.Sprintf("stormo-%.6x-%s", sha256.Sum256([]byte(read(t, file)+real)), run)
}
