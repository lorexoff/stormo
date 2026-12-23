package model

import "testing"

func TestCount(t *testing.T) {
	for n, want := range map[int]string{0: "0 files", 1: "1 file", 2: "2 files"} {
		if got := Count(n, "file"); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

func TestStateAndCauseClasses(t *testing.T) {
	for s, final := range map[JobState]bool{
		JobQueued: false, JobRunning: false, JobSucceeded: true, JobFailed: true,
		JobInfraFailed: true, JobCancelled: true, JobNoNode: true,
	} {
		if s.Final() != final {
			t.Errorf("%s: final %v", s, !final)
		}
	}
	for c, infra := range map[Cause]bool{
		CauseNone: false, CauseCommand: false, CauseArtifacts: false, CauseSetup: false,
		CauseTimeout: false, CauseConfig: false, CauseNodeLost: true, CauseMemory: true,
		CauseDisk: true, CauseSync: true, CauseServices: true, CauseAgentStopped: true,
		CauseCoordinator: true, CauseDeadline: true, CauseTool: true,
	} {
		if c.Infra() != infra {
			t.Errorf("%q: infra %v", c, !infra)
		}
	}
}
