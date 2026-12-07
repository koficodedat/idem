package sched

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/lock"
)

// Design §4.8.4: IDEM_CPUS is floor(cap − other host CPU − the measured CPU of idem's other running jobs), at least
// min(2, floor(cap)) and 1, at most max(1, floor(cap)); cap = ceiling × the VM's CPUs.
func TestIdemCPUsAdvice(t *testing.T) {
	for _, tc := range []struct {
		name      string
		vm, host  float64 // the VM's CPUs, and what the host uses (native leases included)
		container float64 // another idem container job's measured CPU, if any
		native    float64 // another idem native job's measured CPU, if any
		want      int
	}{
		{"cap 10.2, other 3.9, no other idem", 12, 3.9, 0, 0, 6},
		// The cap is floored after the other load is taken from it, not before: 10.2 - 3.1 is 7.1, so 7 (not 10 - 3.1).
		{"cap 10.2, other 3.1 -> 7", 12, 3.1, 0, 0, 7},
		{"other 9.0: at least 2", 12, 9, 0, 0, 2},
		{"other 0: the cap, 10", 12, 0, 0, 0, 10},
		{"VM 2 (cap 1.7)", 2, 0, 0, 0, 1},
		{"VM 1 (cap 0.85)", 1, 0, 0, 0, 1},
		{"VM 4 (cap 3.4), other 3: at least 2", 4, 3, 0, 0, 2},
		{"another idem container at 2.0", 12, 3.9, 2, 0, 4},
		// The host reads the native job too; other leaves it out, and it counts once, as idem's.
		{"another idem native job at 1.0", 12, 4.9, 0, 1, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := Sample{HostCap: Pool{CPU: 12, Mem: 32 * gib}, Host: Pool{CPU: tc.host}, VMCap: Pool{CPU: tc.vm, Mem: 16 * gib}}
			var leases []Lease
			if tc.container > 0 {
				leases = append(leases, Lease{Place: InVM, Measured: Pool{CPU: tc.container}})
			}
			if tc.native > 0 {
				leases = append(leases, Lease{Place: OnHost, Measured: Pool{CPU: tc.native}})
			}
			if got := IdemCPUs(sm, leases, 85); got != tc.want {
				t.Errorf("IdemCPUs = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestLaneOfLegacy(t *testing.T) {
	for _, tc := range []struct {
		name string
		l    Lease
		vm   float64
		want Lane
	}{
		{"0.3 grant at the cap", Lease{Ask: Pool{CPU: 10.2}, Grant: Pool{CPU: 10.2}}, 12, Heavy},
		{"0.3 reduced grant: the ask counts", Lease{Ask: Pool{CPU: 9}, Grant: Pool{CPU: 4.2}}, 12, Heavy},
		{"0.3 exactly half the VM", Lease{Ask: Pool{CPU: 6}, Grant: Pool{CPU: 6}}, 12, Heavy},
		{"0.3 under half the VM", Lease{Ask: Pool{CPU: 5.9}, Grant: Pool{CPU: 5.9}}, 12, Light},
		{"weight only, large", Lease{Weight: Pool{CPU: 8}}, 12, Heavy},
		{"weight only, small", Lease{Weight: Pool{CPU: 3}}, 12, Light},
		{"a small VM makes a small ask heavy", Lease{Ask: Pool{CPU: 2}, Grant: Pool{CPU: 1.7}}, 4, Heavy},
		{"no VM reading: light", Lease{Ask: Pool{CPU: 9}, Grant: Pool{CPU: 9}}, 0, Light},
	} {
		if got := LaneOfLegacy(tc.l, tc.vm); got != tc.want {
			t.Errorf("%s: LaneOfLegacy = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// oldLease03 is a lease file as idem 0.3 wrote it: an ask, a grant, the grant again as the weight, and no lane.
func oldLease03(askCPU, grantCPU float64, mem int64, admitted time.Time) string {
	at := admitted.UTC().Format(time.RFC3339Nano)
	return fmt.Sprintf(`{"Lease":{"ID":"old","Repo":"gamma","Sha":"3f1c2abdeadbeef","Job":"e2e","Place":0,`+
		`"Ask":{"CPU":%v,"Mem":%d},"Grant":{"CPU":%v,"Mem":%d},"Weight":{"CPU":%v,"Mem":%d},"Admitted":"%s",`+
		`"Measured":{"CPU":0,"Mem":0}},"Holder":{"pid":%d,"run":"old-run","repo":"gamma","sha":"3f1c2abdeadbeef","since":"%s"},"Beat":"%s"}`,
		askCPU, mem, grantCPU, mem, grantCPU, mem, at, os.Getpid(), at, at)
}

// Review Focus 4: a 0.3 lease with a 10.2-core grant on a 12-CPU VM holds the heavy slot; a light job still starts.
func TestOldLeaseWithBigGrantHoldsTheHeavySlot(t *testing.T) {
	s := fastStore(t.TempDir())
	now := time.Now()
	writeLease(t, s, oldLease03(10.2, 10.2, 4*gib, now.Add(-time.Minute)))
	ls := s.Leases()
	if len(ls) != 1 || ls[0].Lane != "" {
		t.Fatalf("leases = %+v", ls)
	}
	if d := Admission(base(), ls, gib, Heavy, InVM, 85, 1, now); d.OK || d.Kind != KindLane ||
		!strings.HasPrefix(d.Why, HeavyQueuedPrefix+"gamma e2e @ 3f1c2ab (") {
		t.Errorf("heavy job beside a 0.3 lease granted 10.2 cores: OK %v %s %q, want a lane wait", d.OK, d.Kind, d.Why)
	}
	if d := Admission(base(), ls, gib, Light, InVM, 85, 1, now); !d.OK {
		t.Errorf("light job beside it: %s %q, want admitted", d.Kind, d.Why)
	}
}

// A 0.3 job that started on a reduced grant asked for a heavy job's CPU: it holds the slot too (design §4.8.1).
func TestOldLeaseOnAReducedGrantHoldsTheHeavySlot(t *testing.T) {
	s := fastStore(t.TempDir())
	now := time.Now()
	writeLease(t, s, oldLease03(9, 4.2, 4*gib, now.Add(-time.Minute)))
	if d := Admission(base(), s.Leases(), gib, Heavy, InVM, 85, 1, now); d.OK || d.Kind != KindLane {
		t.Errorf("OK %v %s %q, want a lane wait", d.OK, d.Kind, d.Why)
	}
}

// A lease from before grants has only a weight; 3 cores of 12 is light.
func TestOldLeaseWithWeightOnly(t *testing.T) {
	s := fastStore(t.TempDir())
	now := time.Now()
	at := now.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	writeLease(t, s, fmt.Sprintf(`{"Lease":{"ID":"old","Repo":"a","Weight":{"CPU":3,"Mem":%d},"Admitted":"%s"},"Holder":{"PID":%d,"Since":"%s"},"Beat":"%s"}`,
		gib, at, os.Getpid(), at, at))
	ls := s.Leases()
	if len(ls) != 1 {
		t.Fatalf("leases = %+v", ls)
	}
	if d := Admission(base(), ls, gib, Heavy, InVM, 85, 1, now); !d.OK {
		t.Errorf("heavy job beside a 3-core weight-only lease: %s %q, want admitted", d.Kind, d.Why)
	}
}

// A ticket from 0.3 has no lane: it is light. It holds back the light lane, never the heavy one.
func TestOldTicketIsLight(t *testing.T) {
	s := fastStore(t.TempDir())
	if err := os.MkdirAll(s.ticketDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"Holder":{"pid":%d,"run":"r0","repo":"gamma","sha":"3f1c2abdeadbeef","since":"%s"},"Place":0,"Ask":{"CPU":9,"Mem":1},"Floor":2.25}`,
		os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	if err := os.WriteFile(s.ticketDir()+"/0000000001-aaaa", []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	if w := s.Waiting(); len(w) != 1 || w[0].Lane != Light {
		t.Fatalf("waiting = %+v", w)
	}
	ok := func(Sample, []Lease) Decision { return Decision{OK: true} }
	heavy, err := s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "delta"}, InVM, Heavy, gib)
	if err != nil {
		t.Fatal(err)
	}
	h, w, err := s.try(context.Background(), heavy, InVM, Pool{Mem: gib}, ok)
	if err != nil || h == nil {
		t.Fatalf("a heavy ticket behind a 0.3 ticket must be its lane's head: %q %v", w.why, err)
	}
	h.Release()
	light, _ := s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r2", Repo: "beta"}, InVM, Light, gib)
	h, w, err = s.try(context.Background(), light, InVM, Pool{Mem: gib}, ok)
	if err != nil || h != nil || !strings.HasPrefix(w.why, QueuedPrefix+"gamma @ 3f1c2ab") {
		t.Errorf("a light ticket must wait behind the 0.3 ticket: admitted %v, %q %v", h != nil, w.why, err)
	}
}

// Mixed versions (design §4.8.1): a 0.4 lease leaves Ask and Grant zero, so 0.3 reads its weight. The weight of any
// heavy lease is the cap, 10.2 cores on a 12-CPU VM at 85%, so 0.3 counts it so during its ramp; only a heavy
// container lease records a quota (its `--cpus`).
func TestNewHeavyLeaseWeightIsTheCap(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lane   Lane
		place  Place
		golden string
	}{
		{"heavy container", Heavy, InVM, `{"Ask":{"CPU":0,"Mem":0},"Grant":{"CPU":0,"Mem":0},"Job":"e2e","Lane":"heavy","Measured":{"CPU":0,"Mem":0},` +
			`"Place":0,"Quota":10.2,"Repo":"alpha","Sha":"3f1c2abdeadbeef","Weight":{"CPU":10.2,"Mem":4294967296}}`},
		{"heavy native", Heavy, OnHost, `{"Ask":{"CPU":0,"Mem":0},"Grant":{"CPU":0,"Mem":0},"Job":"e2e","Lane":"heavy","Measured":{"CPU":0,"Mem":0},` +
			`"Place":1,"Repo":"alpha","Sha":"3f1c2abdeadbeef","Weight":{"CPU":10.2,"Mem":4294967296}}`},
		{"light container", Light, InVM, `{"Ask":{"CPU":0,"Mem":0},"Grant":{"CPU":0,"Mem":0},"Job":"e2e","Lane":"light","Measured":{"CPU":0,"Mem":0},` +
			`"Place":0,"Repo":"alpha","Sha":"3f1c2abdeadbeef","Weight":{"CPU":1,"Mem":4294967296}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fastStore(t.TempDir())
			s.Sample = func(context.Context) (Sample, error) { return base(), nil }
			who := lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "alpha", Sha: "3f1c2abdeadbeef", Job: "e2e"}
			tk, err := s.TicketFor(context.Background(), who, tc.place, tc.lane, 4*gib)
			if err != nil {
				t.Fatal(err)
			}
			decide := func(sm Sample, ls []Lease) Decision {
				return Admission(sm, ls, 4*gib, tc.lane, tc.place, 85, 1, time.Now())
			}
			h, err := s.AdmitAs(ctxT(t, 5*time.Second), tk, tc.place, Pool{Mem: 4 * gib}, decide, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Release()
			es, _ := os.ReadDir(s.leaseDir())
			raw, err := os.ReadFile(s.leaseDir() + "/" + es[0].Name())
			if err != nil {
				t.Fatal(err)
			}
			var rec struct{ Lease map[string]any }
			if err := json.Unmarshal(raw, &rec); err != nil {
				t.Fatal(err)
			}
			l := rec.Lease
			delete(l, "ID")
			delete(l, "Admitted")
			got, _ := json.Marshal(l)
			if string(got) != tc.golden {
				t.Errorf("lease\n got %s\nwant %s", got, tc.golden)
			}
			// What 0.3 reads (its store.go): Ask and Grant, unless both are zero; then the weight.
			var old struct {
				Lease struct{ Ask, Grant, Weight Pool }
			}
			if err := json.Unmarshal(raw, &old); err != nil {
				t.Fatal(err)
			}
			if old.Lease.Ask != (Pool{}) || old.Lease.Grant != (Pool{}) {
				t.Errorf("Ask %+v and Grant %+v must be zero so 0.3 reads the weight", old.Lease.Ask, old.Lease.Grant)
			}
		})
	}
}

// Review Focus 7, the store's part: a heavy waiter that holds an exclusive lock is admitted once the lane's holder,
// which needs no lock, releases. The order that rules out the deadlock (a job takes its lock before its ticket,
// design §4.8.3) is the runner's; this test only shows the store adds no wait of its own to it. Task 5a tests the
// runner's order.
func TestLockThenLaneCannotDeadlock(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	locks := t.TempDir()
	alive := func(h lock.Holder) bool { return pidAlive(h.PID) }
	decide := func(sm Sample, ls []Lease) Decision { return Admission(sm, ls, gib, Heavy, InVM, 85, 1, time.Now()) }
	a := lock.Holder{PID: os.Getpid(), RunID: "run-a", Repo: "alpha", Sha: "3f1c2abdeadbeef", Job: "e2e"}
	b := lock.Holder{PID: os.Getpid(), RunID: "run-b", Repo: "beta", Sha: "9a8b7c6d5e4f", Job: "e2e"}

	tb, err := s.TicketFor(context.Background(), b, InVM, Heavy, gib)
	if err != nil {
		t.Fatal(err)
	}
	hb, err := s.AdmitAs(ctxT(t, 5*time.Second), tb, InVM, Pool{Mem: gib}, decide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hb.Release() // safe twice

	relA, err := lock.Acquire(ctxT(t, 5*time.Second), locks, "e2e", a, alive, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer relA()
	ta, err := s.TicketFor(context.Background(), a, InVM, Heavy, gib)
	if err != nil {
		t.Fatal(err)
	}
	noted := make(chan string, 1)
	type result struct {
		h   *Handle
		err error
	}
	done := make(chan result, 1)
	go func() {
		h, err := s.AdmitAs(ctxT(t, 10*time.Second), ta, InVM, Pool{Mem: gib}, decide, func(m string) {
			select {
			case noted <- m:
			default:
			}
		})
		done <- result{h, err}
	}()
	select {
	case m := <-noted:
		if !strings.HasPrefix(m, HeavyQueuedPrefix+"beta e2e @ 9a8b7c6") {
			t.Errorf("A waits for %q, want the heavy lane behind B", m)
		}
	case r := <-done:
		if r.h != nil {
			r.h.Release()
		}
		t.Fatalf("A admitted while B held the heavy lane (err %v)", r.err)
	}
	hb.Release() // B needs no lock, so nothing A holds keeps it from ending
	res := <-done
	if res.err != nil {
		t.Fatalf("A was never admitted: %v", res.err)
	}
	res.h.Release()
}

func TestRanForShowsNoAgeUnderTenSeconds(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{{0, ""}, {-time.Second, ""}, {4 * time.Second, ""}, {12 * time.Second, " (10s)"}, {130 * time.Second, " (2m10s)"}} {
		if got := ranFor(c.d); got != c.want {
			t.Errorf("ranFor(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}
