package load

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/sched"
)

func TestSnapshotSplitsIdemFromOther(t *testing.T) {
	sm := idle()
	sm.VM = sched.Pool{CPU: 5, Mem: 12 * gib}
	sm.VMHost = sched.Pool{CPU: 0.4, Mem: 2 * gib}
	sm.Host = sched.Pool{CPU: 6, Mem: 20 * gib}
	leases := []sched.Lease{{ID: "a", Repo: "gamma", Sha: "3f1c2abdeadbeef", Job: "e2e", Place: sched.InVM, Admitted: t0.Add(-time.Minute),
		Weight: sched.Pool{CPU: 4, Mem: 8 * gib}, Measured: sched.Pool{CPU: 3, Mem: 6 * gib}}}
	waiting := []sched.Waiter{{Seq: 9, Repo: "delta", Since: t0.Add(-time.Minute)}, {Seq: 3, Repo: "beta", Since: t0.Add(-2 * time.Minute)}}
	s := NewSnapshot("observe", 85, sm, leases, waiting, nil, t0)
	if s.VM.OtherCPU != 2 || s.VM.OtherMem != 6*gib || s.VM.IdemCPU != 3 || s.VM.IdemMem != 6*gib {
		t.Errorf("vm %+v", s.VM)
	}
	if s.Version != SnapshotVersion || len(s.Leases) != 1 || s.Leases[0].Place != "vm" || s.Queue[0].Repo != "beta" || s.Queue[1].Position != 2 {
		t.Errorf("%+v", s)
	}
	txt := s.Text()
	for _, want := range []string{"scheduler observe", "ceiling 85%", "3f1c2ab", "e2e", "1. beta", "2. delta", "memory pressure 2"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
	b, err := json.Marshal(s)
	if err != nil || !strings.Contains(string(b), `"version":1`) {
		t.Errorf("%s %v", b, err)
	}
}

func TestSnapshotEmptyAndNoReading(t *testing.T) {
	s := NewSnapshot("off", 85, sched.Sample{}, nil, nil, []string{"docker: not running"}, t0)
	txt := s.Text()
	for _, want := range []string{"(no reading)", "nothing from idem", "empty", "note: docker: not running"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
	b, _ := json.Marshal(s)
	if !strings.Contains(string(b), `"leases":[]`) || !strings.Contains(string(b), `"queue":[]`) {
		t.Errorf("empty lists must be [] not null: %s", b)
	}
}

func TestSnapshotShowsAReducedGrantAndTheQueueFloor(t *testing.T) {
	leases := []sched.Lease{
		{ID: "a", Repo: "gamma", Job: "e2e", Place: sched.InVM, Admitted: t0.Add(-time.Minute),
			Ask: sched.Pool{CPU: 9, Mem: 4 * gib}, Grant: sched.Pool{CPU: 4.2, Mem: 4 * gib}, Weight: sched.Pool{CPU: 4.2, Mem: 4 * gib}},
		{ID: "b", Repo: "gamma", Job: "unit", Place: sched.InVM, Admitted: t0.Add(-time.Minute),
			Ask: sched.Pool{CPU: 2, Mem: gib}, Grant: sched.Pool{CPU: 2, Mem: gib}},
	}
	waiting := []sched.Waiter{
		{Seq: 1, Repo: "delta", Job: "lint", Since: t0.Add(-time.Minute), AskCPU: 9, Floor: 2.25, Why: "queued behind gamma e2e"},
		{Seq: 2, Repo: "beta", Since: t0.Add(-time.Minute), AskCPU: 8, Floor: 8},
	}
	s := NewSnapshot("enforce", 85, idle(), leases, waiting, nil, t0)
	if l := s.Leases[0]; l.AskCPU != 9 || l.GrantCPU != 4.2 || l.WeightCPU != 4.2 {
		t.Errorf("%+v", l)
	}
	if w := s.Queue[0]; w.Job != "lint" || w.AskCPU != 9 || w.FloorCPU != 2.25 || w.Why != "queued behind gamma e2e" {
		t.Errorf("%+v", w)
	}
	txt := s.Text()
	for _, want := range []string{"4.2 of 9.0 cores", "weight 2.0 cpu", "needs at least 2.3 (asks 9.0)", "needs 8.0"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
	if strings.Contains(txt, "weight 4.2") {
		t.Errorf("a reduced lease must say so:\n%s", txt)
	}
}

// A container waiter's floor is capped by the smaller pool's ceiling, as admission caps it (design §4.8.3), also
// when its ticket still has the uncapped floor it was taken with (it is behind another waiter). A native waiter
// needs its whole ask.
func TestQueueFloorIsCappedByTheSmallerPool(t *testing.T) {
	sm := idle()
	sm.VMCap.CPU = 2 // ceiling 1.7
	waiting := []sched.Waiter{
		{Seq: 1, Repo: "delta", Place: sched.InVM, Since: t0, AskCPU: 9, Floor: 2.25},
		{Seq: 2, Repo: "beta", Place: sched.OnHost, Since: t0, AskCPU: 9, Floor: 9},
	}
	s := NewSnapshot("enforce", 85, sm, nil, waiting, nil, t0)
	if f := s.Queue[0].FloorCPU; math.Abs(f-1.7) > 1e-9 {
		t.Errorf("container waiter's floor %v, want 1.7", f)
	}
	if f := s.Queue[1].FloorCPU; f != 9 {
		t.Errorf("native waiter's floor %v, want its ask", f)
	}
	txt := s.Text()
	for _, want := range []string{"needs at least 1.7 (asks 9.0)", "needs 9.0"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
}

// The view names each lease's lane and a heavy one's quota, who holds the heavy slot, and each lane's queue with the
// plain note of what it waits for (design §4.8.5, §4.8.9).
func TestSnapshotShowsLanesQuotaAndTheHeavySlot(t *testing.T) {
	sm := idle()
	sm.VMCap = sched.Pool{CPU: 12, Mem: 17 * gib}
	leases := []sched.Lease{
		{ID: "a", Repo: "alpha", Sha: "3f1c2abdeadbeef", Job: "e2e", Place: sched.InVM, Lane: sched.Heavy, Quota: 10.2, Admitted: t0.Add(-130 * time.Second),
			Ask: sched.Pool{Mem: 6 * gib}, Grant: sched.Pool{Mem: 6 * gib}, Weight: sched.Pool{CPU: 10.2, Mem: 6 * gib}},
		{ID: "b", Repo: "beta", Job: "unit", Place: sched.InVM, Lane: sched.Light, Admitted: t0.Add(-time.Minute),
			Ask: sched.Pool{CPU: 2, Mem: gib}, Grant: sched.Pool{CPU: 2, Mem: gib}},
		{ID: "c", Repo: "gamma", Job: "old", Place: sched.InVM, Admitted: t0.Add(-time.Minute), // a 0.3 lease: no lane
			Ask: sched.Pool{CPU: 2, Mem: gib}, Grant: sched.Pool{CPU: 2, Mem: gib}},
	}
	waiting := []sched.Waiter{
		{Seq: 1, Repo: "delta", Job: "lint", Lane: sched.Light, Since: t0.Add(-time.Minute), Why: "queued behind beta unit @ 1111111, position 1"},
		{Seq: 2, Repo: "alpha", Sha: "9a8b7c6dead", Job: "e2e", Place: sched.InVM, Lane: sched.Heavy, Since: t0.Add(-2 * time.Minute),
			Why: sched.HeavyQueuedPrefix + "alpha e2e @ 3f1c2ab (2m10s)"},
		{Seq: 3, Repo: "beta", Job: "e2e", Place: sched.InVM, Lane: sched.Heavy, Since: t0.Add(-time.Minute),
			Why: sched.HeavyQueuedPrefix + "alpha e2e @ 9a8b7c6, position 2"},
	}
	s := NewSnapshot("enforce", 85, sm, leases, waiting, nil, t0)
	if l := s.Leases[0]; l.Lane != "heavy" || l.QuotaCPU != 10.2 {
		t.Errorf("%+v", l)
	}
	if l := s.Leases[1]; l.Lane != "light" || l.QuotaCPU != 0 {
		t.Errorf("%+v", l)
	}
	if l := s.Leases[2]; l.Lane != "light" {
		t.Errorf("a lease with no lane and a small ask is light: %+v", l)
	}
	if w := s.Queue[1]; w.Lane != "heavy" || w.LanePosition != 1 || w.Position != 2 || w.QuotaCPU != 10.2 {
		t.Errorf("%+v", w)
	}
	if w := s.Queue[2]; w.LanePosition != 2 || w.Position != 3 {
		t.Errorf("%+v", w)
	}
	if w := s.Queue[0]; w.Lane != "light" || w.LanePosition != 1 || w.QuotaCPU != 0 {
		t.Errorf("%+v", w)
	}
	txt := s.Text()
	for _, want := range []string{"heavy  alpha", "10.2 cpu quota", "light  beta", "heavy slot held by alpha e2e @ 3f1c2ab (2m10s)",
		"heavy lane: 2 waiting", "light lane: 1 waiting", "1. alpha e2e @ 9a8b7c6", "2. beta e2e",
		"queued for the heavy lane behind alpha e2e @ 9a8b7c6, position 2"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
	b, _ := json.Marshal(s)
	for _, want := range []string{`"lane":"heavy"`, `"quotaCpu":10.2`, `"lanePosition":2`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("json lacks %s: %s", want, b)
		}
	}
}

// With no heavy lease or waiter the view says nothing about the heavy lane, and the old queue text still holds.
func TestSnapshotWithOnlyLightJobsSaysNothingOfTheHeavyLane(t *testing.T) {
	leases := []sched.Lease{{ID: "a", Repo: "gamma", Job: "unit", Place: sched.InVM, Admitted: t0, Ask: sched.Pool{CPU: 2}, Grant: sched.Pool{CPU: 2}}}
	s := NewSnapshot("enforce", 85, idle(), leases, []sched.Waiter{{Seq: 1, Repo: "beta", Since: t0}}, nil, t0)
	txt := s.Text()
	if strings.Contains(txt, "heavy") || !strings.Contains(txt, "1. beta") {
		t.Errorf("%s", txt)
	}
}
