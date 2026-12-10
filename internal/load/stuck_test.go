package load

import (
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/sched"
)

// A live holder is never freed by idem, however long it holds (a stopped process is the owner's to resolve), so the
// view says which ones have held for over 12 hours, and what to do.
func TestLoadNamesAHolderOlderThan12Hours(t *testing.T) {
	leases := []sched.Lease{
		{ID: "a", Repo: "alpha", Sha: "3f1c2abdeadbeef", Job: "e2e", Admitted: t0.Add(-13 * time.Hour), Lane: sched.Heavy},
		{ID: "b", Repo: "beta", Job: "unit", Admitted: t0.Add(-time.Hour)},
	}
	waiting := []sched.Waiter{{Seq: 1, Repo: "gamma", Job: "lint", Since: t0.Add(-30 * time.Hour)}}
	s := NewSnapshot("enforce", 85, idle(), leases, waiting, nil, t0)
	got := s.StuckHolders()
	if len(got) != 2 || !strings.Contains(got[0], "gamma lint") || !strings.Contains(got[1], "alpha e2e") { // oldest first
		t.Fatalf("stuck holders %q", got)
	}
	txt := s.Text()
	if !strings.Contains(txt, "over 12h") || strings.Contains(txt, "over 12h: beta") {
		t.Errorf("text:\n%s", txt)
	}
	if !strings.Contains(txt, "stop it yourself") {
		t.Errorf("the text does not say who frees a stuck holder:\n%s", txt)
	}
}

func TestLoadSaysNothingOfHoldersUnder12Hours(t *testing.T) {
	leases := []sched.Lease{{ID: "a", Repo: "alpha", Job: "e2e", Admitted: t0.Add(-11 * time.Hour)}}
	s := NewSnapshot("enforce", 85, idle(), leases, nil, nil, t0)
	if got := s.StuckHolders(); len(got) != 0 {
		t.Errorf("stuck holders %q", got)
	}
	if strings.Contains(s.Text(), "over 12h") {
		t.Errorf("text:\n%s", s.Text())
	}
}
