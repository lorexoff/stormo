package runner

import (
	"context"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// To open a named pipe waits for its other end, and the time limit of the job
// ends only its commands.
func TestAPipeStopsNoJob(t *testing.T) {
	junit := junitJob("mkdir -p reports && mkfifo reports/a.xml")
	junit.Suite.Reports = []string{"reports/*.xml"}
	replaced := junitJob("true")
	replaced.Setup = "cd .. && rm -rf src && mkfifo src"
	pnpm := config.Job{Suite: &config.Suite{Type: config.SuitePnpm, Filter: []string{"./libs/**"}}}
	for name, c := range map[string]struct {
		files      files
		setup, pre string
		job        config.Job
		code       int
	}{
		"a folder, by the setup":        {files{"a/x": "x"}, "rm -r a && mkfifo a", "", config.Job{Run: "true"}, model.ExitOK},
		"a file, by the setup":          {files{"a/x": "x"}, "rm a/x && mkfifo a/x", "", config.Job{Run: "true"}, model.ExitOK},
		"the services file":             {files{config.ServicesFile: "services: {db: {image: x}}\n"}, "rm stormo.services.yml && mkfifo stormo.services.yml", "", config.Job{Run: "true", Needs: config.Needs{Services: []string{"db"}}}, model.ExitInfra},
		"a package.json":                {suiteRepo(), "rm libs/*/package.json && for d in libs/*; do mkfifo $d/package.json; done", "exit 0\n", pnpm, model.ExitConfig},
		"the report of a package":       {suiteRepo(), "", `for a in "$@"; do case "$a" in --outputFile.junit=*) mkfifo "${a#*=}" ;; esac; done`, pnpm, model.ExitJobFailed},
		"a junit report":                {files{"a": "x"}, "", "", junit, model.ExitJobFailed},
		"the folder of the job":         {files{"a": "x"}, "", "", config.Job{Run: "cd .. && rm -rf src && mkfifo src", Artifacts: []string{"out/**"}}, model.ExitJobFailed},
		"that folder, before a suite":   {files{"a": "x"}, "", "", replaced, model.ExitInfra},
		"that folder, by a junit suite": {files{"a": "x"}, "", "", junitJob("cd .. && rm -rf src && mkfifo src"), model.ExitJobFailed},
	} {
		t.Run(name, func(t *testing.T) {
			if c.pre != "" {
				fakePnpm(t, c.pre)
			}
			ws, req, log := request(t, c.files, c.job)
			req.Setup = c.setup
			done := make(chan Result, 1)
			go func() { done <- Run(context.Background(), ws, req) }()
			select {
			case r := <-done:
				if r.ExitCode != c.code {
					t.Errorf("got %+v\n%s", r, log)
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("the job waits for a pipe\n%s", log)
			}
		})
	}
}
