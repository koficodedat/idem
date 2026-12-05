package load

import (
	"encoding/json"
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
