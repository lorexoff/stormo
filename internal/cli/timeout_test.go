package cli

import (
	"path/filepath"
	"testing"

	"github.com/lorexoff/stormo/internal/model"
)

// A timeout is not the code's fault, here as on a node.
func TestLocalTimeoutExitsAsInfrastructure(t *testing.T) {
	l := newLocal(t)
	write(t, filepath.Join(l.app.Cwd, "stormo.yaml"), `project: example
jobs:
  held:
    run: sleep 30
    timeout: 1s
    needs: { location: local }
`, 0o600)
	l.want(model.ExitInfra, "run", "held", "--json")
	v := view(t, l.out.String())
	if v.Job.State != model.JobInfraFailed || v.Job.Outcome.ExitCode != model.ExitInfra || v.Job.Outcome.Cause != model.CauseTimeout {
		t.Errorf("job %+v", v.Job)
	}
}
