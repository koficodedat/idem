package core_test

import (
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// A paused engine keeps accepting runs but starts nothing, so a hub that is draining finishes what it has and no more.
func TestPauseStopsDispatchOfWaitingRuns(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("a", "feature-a", "a")) // takes the only slot; its worker has not run yet
	r.eng.Pause()
	r.submit(sub("b", "feature-b", "b"))
	r.settle()
	if got := r.get("a").State; got != api.StateDone {
		t.Errorf("run a: state %s, want done", got)
	}
	if got := r.get("b").State; got != api.StateQueued {
		t.Errorf("run b: state %s, want queued (paused)", got)
	}
	if n := r.worker.CallsFor(hex40("b")); n != 0 {
		t.Errorf("worker ran b %d times while paused", n)
	}
}
