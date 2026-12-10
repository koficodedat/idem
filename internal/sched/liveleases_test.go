package sched

import (
	"os"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/lock"
)

// LiveLeases lists what holds the machine without touching a file: a lease whose holder is gone is left out of the
// list and left on disk, for a reader that is allowed to clean up (Leases) to remove.
func TestLiveLeasesRemovesNothing(t *testing.T) {
	s := fastStore(t.TempDir())
	live, err := s.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "alpha", Job: "e2e"}, InVM, Light, gib, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Release()
	gone := time.Now().Add(-time.Minute)
	writeGoneLease(t, s, "gone", Light, lock.Holder{PID: 1 << 30, RunID: "r-gone", Repo: "beta", Job: "unit", Since: gone})
	got := s.LiveLeases()
	if len(got) != 1 || got[0].Repo != "alpha" {
		t.Fatalf("live leases %+v, want only alpha's", got)
	}
	if n := len(s.leaseFiles()); n != 2 {
		t.Errorf("%d lease files after a read-only listing, want both still there", n)
	}
	if n := len(s.Leases()); n != 1 {
		t.Errorf("Leases lists %d", n)
	}
	if n := len(s.leaseFiles()); n != 1 {
		t.Errorf("%d lease files after Leases, want the stale one removed", n)
	}
}
