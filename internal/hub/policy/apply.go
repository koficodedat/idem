package policy

import (
	"slices"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// Apply returns the run after the decision. It is total: a decision that does not fit the run's state changes
// nothing, and a done run never changes. The engine uses it to write runs; the tests use it to replay events.
func Apply(r api.Run, d Decision, now time.Time) api.Run {
	if r.State.Terminal() {
		return r
	}
	switch d.Op {
	case OpDispatch:
		if r.State == api.StateQueued && r.AttachedTo == "" {
			r.State = api.StatePreparing
		}
	case OpStart:
		if r.State == api.StatePreparing {
			r.State = api.StateRunning
			if r.Started.IsZero() {
				r.Started = now
			}
		}
	case OpRequeue:
		if r.State.Active() {
			r = requeue(r, d)
		}
	case OpFinish, OpInterrupt:
		if r.State == api.StateQueued || r.State.Active() {
			r = finish(r, d, now)
		}
	case OpAttach:
		if r.State == api.StateQueued && r.AttachedTo == "" {
			r.AttachedTo = d.By
		}
	case OpRelease:
		if r.State == api.StateQueued {
			r.AttachedTo = ""
		}
	case OpDone:
		if r.State == api.StatePosting {
			r.State = api.StateDone
		}
	}
	return r
}

// requeue puts the run back in the queue with its original submit time, so it keeps its place.
func requeue(r api.Run, d Decision) api.Run {
	r.State = api.StateQueued
	if d.Restart {
		r.Restarts++
		return r
	}
	r.Attempt++
	r.Requeued = append(slices.Clone(r.Requeued), d.Reason)
	return r
}

// finish decides the outcome. The run moves to posting; the engine writes the final status to the outbox.
func finish(r api.Run, d Decision, now time.Time) api.Run {
	r.State = api.StatePosting
	r.Outcome = d.Outcome
	r.Reason = d.Reason
	r.Detail = d.Detail
	r.Ended = now
	if d.Outcome == api.OutcomeSuperseded {
		r.SupersededBy = d.By
	}
	return r
}
