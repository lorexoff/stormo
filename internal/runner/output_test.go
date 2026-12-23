package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// The packages of a suite write at the same time. A value that one
// of them writes in two pieces is hidden whatever the others write in between.
func TestSecretCutByAnotherPackageIsHidden(t *testing.T) {
	sync := t.TempDir()
	fakePnpm(t, `cd '`+sync+`'
await() { i=0; while [ ! -e "$1" ] && [ $i -lt 100 ]; do sleep 0.05; i=$((i+1)); done; sleep 0.2; }
case "$*" in
*libs/a*) printf 'got s3cr3t'; touch half; await other; echo '-value' ;;
*) await half; echo 'other package'; touch other ;;
esac
`+reportScript)
	job := config.Job{Suite: &config.Suite{Type: config.SuitePnpm, Filter: []string{"./libs/**"}}}
	ws, req, log := request(t, suiteRepo(), job)
	req.Secrets = map[string]string{"TOKEN": "s3cr3t-value"}
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("%+v\n%s", r, log)
	}
	if got := log.String(); strings.Contains(got, "s3cr3t") || strings.Contains(got, "-value") ||
		!strings.Contains(got, "***") || !strings.Contains(got, "other package\n") {
		t.Fatalf("%s", got)
	}
}

// brokenLog takes a few writes, then the disk is full.
type brokenLog struct{ left int }

func (b *brokenLog) Write(p []byte) (int, error) {
	if b.left--; b.left < 0 {
		return 0, &os.PathError{Op: "write", Path: "log", Err: syscall.ENOSPC}
	}
	return len(p), nil
}

// A log that cannot be written neither ends the command nor passes
// for its fault.
func TestLogThatCannotBeWrittenIsAMachineFault(t *testing.T) {
	// More than the pipe holds: the command ends only if somebody goes on reading.
	// It starts no process, so that a busy machine does not reach the timeout.
	chatter := "i=0; while [ $i -lt 200 ]; do echo " + strings.Repeat("line ", 400) + "$i; i=$((i+1)); done; touch done"
	for name, c := range map[string]struct {
		job   config.Job
		exit  int
		cause model.Cause
	}{
		"success": {config.Job{Run: chatter}, model.ExitInfra, model.CauseDisk},
		"failure": {config.Job{Run: chatter + "; exit 1"}, model.ExitInfra, model.CauseDisk},
		"suite":   {junitJob(chatter + "; " + writes("a.xml", green)), model.ExitInfra, model.CauseDisk},
		// These are what they are, with or without a log.
		"timeout":       {config.Job{Run: chatter + "; sleep 30", Timeout: 2 * time.Second}, model.ExitInfra, model.CauseTimeout},
		"configuration": {config.Job{Run: "true", Env: map[string]string{"X": "{{db.port}}"}}, model.ExitConfig, model.CauseConfig},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ws, req, _ := request(t, files{"x": ""}, c.job)
			req.Log = &brokenLog{left: 3}
			if name == "configuration" {
				req.Log = &brokenLog{}
			}
			r := Run(context.Background(), ws, req)
			if r.ExitCode != c.exit || r.Cause != c.cause || r.Stage == StageDone {
				t.Fatalf("%+v", r)
			}
			if c.cause == model.CauseDisk && (!strings.Contains(r.Reason, "log") || !strings.Contains(r.Summary, "no space left on device")) {
				t.Errorf("%q", r.Summary)
			}
			if _, err := os.Stat(filepath.Join(ws.Dir(), "done")); err != nil && c.cause != model.CauseConfig {
				t.Errorf("the command was ended: %v", err)
			}
		})
	}
}

// Neither the log nor the failures of a report show a value that a
// command has encoded.
func TestEncodedSecretsAreHidden(t *testing.T) {
	const encoded = "czNjcjN0LXZhbHVl" // Base64 of s3cr3t-value
	job := junitJob("echo sent " + encoded + "; " + writes("a.xml", `<testsuite><testcase name="n"><failure message="sent `+encoded+`"/></testcase></testsuite>`))
	ws, req, log := request(t, files{"x": ""}, job)
	req.Secrets = map[string]string{"TOKEN": "s3cr3t-value"}
	r := Run(context.Background(), ws, req)
	if all := log.String() + told(r); strings.Contains(all, encoded) || strings.Count(all, "sent ***") != 2 {
		t.Fatalf("%s", all)
	}
}
