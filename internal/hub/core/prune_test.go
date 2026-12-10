package core_test

import (
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// A hub that runs for months must not keep every run it ever had: Prune forgets finished runs older than the cutoff,
// in memory and on disk, and nothing else.
func TestPruneForgetsOldFinishedRunsOnly(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("old", "feature-old", "old"))
	r.settle() // done
	r.clock.Advance(20 * 24 * time.Hour)
	hold := r.submit(sub("newer", "feature-w", "w")) // finished, but newer than the cutoff
	r.submit(sub("recent", "feature-r", "r"))
	r.settle()
	oldRun := r.get("old")
	if oldRun.State != api.StateDone {
		t.Fatalf("setup: old run is %s", oldRun.State)
	}
	cutoff := r.clock.Now().Add(-14 * 24 * time.Hour)
	n, err := r.eng.Prune(cutoff)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want exactly the old run", n, err)
	}
	if _, ok := r.eng.Get(oldRun.ID); ok {
		t.Error("the old run is still in memory")
	}
	if runs, _, _ := r.store.LoadRuns(); len(runs) != 2 {
		t.Errorf("%d runs on disk, want the 2 newer ones", len(runs))
	}
	if evs, _ := r.store.Events(oldRun.ID); len(evs) != 0 {
		t.Errorf("the old run's events are still on disk: %d", len(evs))
	}
	if _, ok := r.eng.Get(hold.ID); !ok {
		t.Error("a newer run was pruned")
	}
	r.noErrors()
}

func TestPruneKeepsAnUnfinishedRunWhateverItsAge(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.eng.Pause() // it never starts
	r.submit(sub("stuck", "feature-s", "s"))
	r.clock.Advance(60 * 24 * time.Hour)
	n, err := r.eng.Prune(r.clock.Now().Add(-14 * 24 * time.Hour))
	if err != nil || n != 0 {
		t.Fatalf("pruned %d, %v; a queued run must stay", n, err)
	}
}

func TestPruneOfNothingIsFine(t *testing.T) {
	r := newRig(t, policy.Settings{})
	if n, err := r.eng.Prune(r.clock.Now()); err != nil || n != 0 {
		t.Fatalf("pruned %d, %v", n, err)
	}
}
