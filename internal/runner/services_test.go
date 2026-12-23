package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// A services file that breaks a rule is the project's mistake: another attempt
// would end the same way. Docker failing is the machine's.
func TestServicesFileAgainstTheRulesIsConfiguration(t *testing.T) {
	const running = `{"Service":"db","State":"running","Publishers":[{"URL":"127.0.0.1","TargetPort":1,"PublishedPort":2}]}`
	for name, c := range map[string]struct {
		config, ps string
		cause      model.Cause
		exit       int
	}{
		"network mode":   {`{"services":{"db":{"network_mode":"host"}}}`, running, model.CauseConfig, model.ExitConfig},
		"port":           {`{"services":{"db":{"ports":[{"host_ip":"0.0.0.0","target":1}]}}}`, running, model.CauseConfig, model.ExitConfig},
		"network":        {`{"networks":{"default":{"name":"dev_default"}}}`, running, model.CauseConfig, model.ExitConfig},
		"driver":         {`{"networks":{"lan":{"driver":"macvlan"}}}`, running, model.CauseConfig, model.ExitConfig},
		"volume":         {`{"volumes":{"pg":{"external":true}}}`, running, model.CauseConfig, model.ExitConfig},
		"container name": {`{"services":{"db":{"container_name":"dev-db"}}}`, running, model.CauseConfig, model.ExitConfig},
		"bind mount":     {`{"services":{"db":{"volumes":[{"type":"bind","source":"/home/u/pgdata","target":"/data"}]}}}`, running, model.CauseConfig, model.ExitConfig},
		"published port": {`{}`, `{"Service":"db","State":"running","Publishers":[{"URL":"0.0.0.0","TargetPort":1,"PublishedPort":2}]}`, model.CauseConfig, model.ExitConfig},
		"not an answer":  {`docker is not well`, running, model.CauseServices, model.ExitInfra},
		"not started":    {`{}`, `{"Service":"db","State":"exited","ExitCode":1}`, model.CauseServices, model.ExitInfra},
	} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			script := "#!/bin/sh\ncase \"$*\" in\n*\" config \"*) echo '" + c.config + "' ;;\n*\" ps \"*) echo '" + c.ps + "' ;;\n*\" up \"*) exit 1 ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			job := config.Job{Run: "echo ran", Needs: config.Needs{Services: []string{"db"}}}
			ws, req, log := request(t, files{config.ServicesFile: "services: {db: {image: x}}\n"}, job)
			r := Run(context.Background(), ws, req)
			if r.Cause != c.cause || r.ExitCode != c.exit || r.Stage != StageServices || r.Reason == "" {
				t.Fatalf("got %+v\n%s", r, log)
			}
		})
	}
}
