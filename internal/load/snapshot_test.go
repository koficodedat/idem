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
	leases := []sched.Lease{{ID: "a", Repo: "puhls", Sha: "3f1c2abdeadbeef", Job: "e2e", Place: sched.InVM, Admitted: t0.Add(-time.Minute),
		Weight: sched.Pool{CPU: 4, Mem: 8 * gib}, Measured: sched.Pool{CPU: 3, Mem: 6 * gib}}}
	waiting := []sched.Waiter{{Seq: 9, Repo: "trigger", Since: t0.Add(-time.Minute)}, {Seq: 3, Repo: "duly", Since: t0.Add(-2 * time.Minute)}}
	s := NewSnapshot("observe", 85, sm, leases, waiting, nil, t0)
	if s.VM.OtherCPU != 2 || s.VM.OtherMem != 6*gib || s.VM.IdemCPU != 3 || s.VM.IdemMem != 6*gib {
		t.Errorf("vm %+v", s.VM)
	}
	if s.Version != SnapshotVersion || len(s.Leases) != 1 || s.Leases[0].Place != "vm" || s.Queue[0].Repo != "duly" || s.Queue[1].Position != 2 {
		t.Errorf("%+v", s)
	}
	txt := s.Text()
	for _, want := range []string{"scheduler observe", "ceiling 85%", "3f1c2ab", "e2e", "1. duly", "2. trigger", "memory pressure 2"} {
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
