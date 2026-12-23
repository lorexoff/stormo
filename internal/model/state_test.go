package model

import "testing"

// The local run and the coordinator close a job with the same state.
func TestFailedState(t *testing.T) {
	for cause, want := range map[Cause]JobState{
		CauseCommand: JobFailed, CauseSetup: JobFailed, CauseArtifacts: JobFailed, CauseConfig: JobFailed,
		CauseTimeout: JobInfraFailed, CauseServices: JobInfraFailed, CauseMemory: JobInfraFailed, CauseNodeLost: JobInfraFailed,
	} {
		if got := FailedState(cause); got != want {
			t.Errorf("%s: %s, want %s", cause, got, want)
		}
	}
}
