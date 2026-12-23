package store

import (
	"slices"

	"github.com/lorexoff/stormo/internal/model"
)

// next decides what follows an unsuccessful attempt. past holds the causes of
// earlier started attempts, oldest first, excluding this one.
func next(never bool, past []model.Cause, now model.Cause) (state model.JobState, requeue bool) {
	retry := now.Infra()
	state = model.FailedState(now)
	if now == model.CauseSetup || now == model.CauseTimeout {
		retry = !slices.Contains(past, now) // once per cause
	}
	if retry && !never && len(past)+1 < model.MaxAttempts {
		return model.JobQueued, true
	}
	return state, false
}
