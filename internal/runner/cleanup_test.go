package runner

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// servicesJob needs a service of a fake docker, whose up and down run the given
// shell commands. The first down, before up, cleans and succeeds.
func servicesJob(t *testing.T, up, down, run string) (context.Context, func() Result, *lockedBuffer) {
	t.Helper()
	bin := t.TempDir()
	marker := filepath.Join(bin, "up")
	script := `#!/bin/sh
case "$*" in
*" config "*) echo '{}' ;;
*" up "*) touch '` + marker + `'; ` + up + ` ;;
*" ps "*) [ -e '` + marker + `.failed' ] && echo '{"Service":"db","State":"exited","ExitCode":1}' && exit
	echo '{"Service":"db","State":"running"}' ;;
*" down "*) [ -e '` + marker + `' ] || exit 0; ` + down + ` ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	job := config.Job{Run: run, Needs: config.Needs{Services: []string{"db"}}}
	ws, req, log := request(t, files{config.ServicesFile: "services: {db: {image: x}}\n"}, job)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ctx = context.WithValue(ctx, cancelKey{}, cancel)
	return ctx, func() Result { return Run(ctx, ws, req) }, log
}

type cancelKey struct{}

var byHand = regexp.MustCompile(`cd / && docker compose -p stormo-[0-9a-f]{12}-1 down -v --remove-orphans`)

// Containers left behind must be told, with the command that removes them.
func TestFailedCleanupIsReported(t *testing.T) {
	_, run, log := servicesJob(t, ":", "echo daemon gone >&2; exit 1", "echo ran")
	r := run()
	if r.ExitCode != model.ExitOK || r.Stage != StageDone || r.Cause != model.CauseNone {
		t.Errorf("the result of the job changed: %+v", r)
	}
	for what, text := range map[string]string{"log": log.String(), "summary": r.Summary} {
		if !byHand.MatchString(text) || !strings.Contains(text, "daemon gone") || !strings.Contains(text, "warning") {
			t.Errorf("%s: %q", what, text)
		}
	}
}

func TestFailedCleanupAfterAFailedStartIsReported(t *testing.T) {
	_, run, log := servicesJob(t, `touch "${0%/*}/up.failed"; exit 1`, "exit 1", "echo ran")
	// up fails and nothing is running.
	r := run()
	if r.Cause != model.CauseServices {
		t.Fatalf("got %+v\n%s", r, log)
	}
	for what, text := range map[string]string{"log": log.String(), "summary": r.Summary} {
		if !byHand.MatchString(text) {
			t.Errorf("%s: %q", what, text)
		}
	}
}

// What stops a job while its services start is not their fault.
func TestCancelWhileServicesStart(t *testing.T) {
	ctx, run, log := servicesJob(t, "sleep 30", ":", "echo ran")
	cancel := ctx.Value(cancelKey{}).(context.CancelFunc)
	time.AfterFunc(time.Second, cancel)
	r := run()
	if !r.Cancelled || r.Cause != model.CauseNone || r.ExitCode != model.ExitJobFailed || r.Stage != StageServices {
		t.Fatalf("got %+v\n%s", r, log)
	}
}

func TestTimeoutWhileServicesStart(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/sh
case "$*" in
*" config "*) echo '{}' ;;
*" up "*) sleep 30 ;;
*" ps "*) echo '[]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	job := config.Job{Run: "echo ran", Timeout: time.Second, Needs: config.Needs{Services: []string{"db"}}}
	ws, req, log := request(t, files{config.ServicesFile: "services: {db: {image: x}}\n"}, job)
	r := Run(context.Background(), ws, req)
	if r.Cause != model.CauseTimeout || r.Stage != StageServices {
		t.Fatalf("got %+v\n%s", r, log)
	}
}
