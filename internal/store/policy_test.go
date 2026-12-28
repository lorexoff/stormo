package store

import (
	"testing"

	"github.com/lorexoff/stormo/internal/model"
)

func TestNext(t *testing.T) {
	const (
		command   = model.CauseCommand
		artifacts = model.CauseArtifacts
		conf      = model.CauseConfig
		setup     = model.CauseSetup
		timeout   = model.CauseTimeout
		lost      = model.CauseNodeLost
		disk      = model.CauseDisk
		memory    = model.CauseMemory
	)
	type causes = []model.Cause
	for _, c := range []struct {
		never bool
		past  causes
		now   model.Cause
		want  model.JobState
	}{
		{false, nil, command, model.JobFailed},
		{false, nil, artifacts, model.JobFailed},
		{false, nil, conf, model.JobFailed},
		{false, nil, setup, model.JobQueued},
		{false, causes{setup}, setup, model.JobFailed},
		{false, causes{lost}, setup, model.JobQueued},
		{false, nil, timeout, model.JobInfraFailed}, // never by itself: it would hold a node for twice the limit
		{false, causes{timeout}, timeout, model.JobInfraFailed},
		{false, causes{lost}, timeout, model.JobInfraFailed},
		{false, causes{lost, disk}, setup, model.JobFailed},
		{false, causes{lost, disk}, timeout, model.JobInfraFailed},
		{false, causes{lost}, disk, model.JobQueued},
		{false, causes{lost, disk}, memory, model.JobInfraFailed},
		{true, nil, setup, model.JobFailed},
		{true, nil, lost, model.JobInfraFailed},
		{true, nil, timeout, model.JobInfraFailed},
		{false, nil, model.CauseNone, model.JobFailed}, // a failure without a cause must still end
	} {
		state, requeue := next(c.never, c.past, c.now)
		if state != c.want || requeue != (c.want == model.JobQueued) {
			t.Errorf("next(%v, %v, %s) = %s, %v; want %s", c.never, c.past, c.now, state, requeue, c.want)
		}
	}
}
