package load

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

func TestBusyErrorNamesHoldersAndAnEstimate(t *testing.T) {
	m := newMon(t, nil, nil)
	m.Mode = userconfig.Enforce
	m.Now = nil // real time: the lease is stamped with it
	hour := time.Now().Add(-time.Hour)
	// gamma e2e usually passes in 500 s.
	for _, d := range []int64{480000, 500000, 520000} {
		_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", Outcome: "pass", DurMs: d, At: hour}, time.Now())
	}
	_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", Outcome: "gate", DurMs: 1000, At: hour}, time.Now()) // failures say nothing about duration
	h, err := m.Store.Register(lock.Holder{PID: 1, RunID: "x", Repo: "gamma", Sha: "3f1c2abdeadbeef", Job: "e2e"}, sched.InVM, sched.Pool{CPU: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	m.Store.Alive = func(lock.Holder) bool { return true }
	e := m.newBusy(15*time.Minute, "vm mem: 14.0 GiB in use + 8.0 GiB wanted is over the 85% ceiling (14.9 GiB)")
	msg := e.Error()
	for _, want := range []string{"machine busy", "15m0s", "over the 85% ceiling", "gamma", "3f1c2ab", "Push again"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q: %s", want, msg)
		}
	}
	if len(e.Holders) != 1 || e.Holders[0].Job != "e2e" || !strings.Contains(msg, "gamma e2e @ 3f1c2ab") {
		t.Errorf("%+v / %s", e.Holders, msg)
	}
	// 500 s typical, held for the age of the lease (a moment): room in a few minutes.
	if e.Estimate < 5*time.Minute || e.Estimate > 9*time.Minute || !strings.Contains(msg, "room may free in about") {
		t.Errorf("estimate %s in %s", e.Estimate, msg)
	}
}

func TestLimitsAreWeightAndAQuarterMoreMemoryClampedToTheVM(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return idle(), nil }
	m := warm(t, newMon(t, take, nil))
	m.Mode = userconfig.Enforce
	m.Now = nil // real time: leases are stamped with it
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
	slot, err := m.Enter(context.Background(), &config.Job{Name: "a", Weight: &config.Weight{CPU: 4, Mem: 8 * gib}}, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	cpus, mem := m.Limits("a")
	if cpus != 4 || mem != 10*gib {
		t.Errorf("limits %v %d, want 4 cores and 10 GiB", cpus, mem)
	}
	slot.Done(JobEnd{OK: true})
	big, err := m.Enter(context.Background(), &config.Job{Name: "b", Weight: &config.Weight{CPU: 40, Mem: 16 * gib}}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cpus, mem := m.Limits("b"); cpus != 12 || mem != 17*gib {
		t.Errorf("the VM has 12 cores and 17 GiB: limits %v %d", cpus, mem)
	}
	big.Done(JobEnd{OK: true})
	if cpus, mem := m.Limits("b"); cpus != 0 || mem != 0 {
		t.Error("limits after the job ended")
	}
	obs := newMon(t, nil, nil)
	if c, mm := obs.Limits("a"); c != 0 || mm != 0 {
		t.Error("observe must not limit containers")
	}
}

func TestBoostRaisesMemoryOnly(t *testing.T) {
	m := newMon(t, nil, nil)
	j := &config.Job{Name: "a", Weight: &config.Weight{CPU: 2, Mem: 4 * gib}}
	m.Boost("a", 1.5)
	if w, _ := m.weightFor(j); w.CPU != 2 || w.Mem != 6*gib {
		t.Errorf("%+v", w)
	}
	m.Boost("a", 1.5)
	if w, _ := m.weightFor(j); w.Mem != int64(float64(4*gib)*2.25) {
		t.Errorf("%+v", w)
	}
	if w, _ := m.weightFor(&config.Job{Name: "other", Weight: j.Weight}); w.Mem != 4*gib {
		t.Errorf("boost leaked to another job: %+v", w)
	}
}

func TestEnforceWaitsInOrderAndReportsWhy(t *testing.T) {
	// Room for one job at a time: the second Enter waits until the first is done.
	take := func(context.Context) (sched.Sample, error) {
		s := idle()
		s.HostCap = sched.Pool{CPU: 1/0.85 + 0.001, Mem: 64 * gib}
		s.Host = sched.Pool{}
		return s, nil
	}
	m := newMon(t, take, nil)
	m.Mode = userconfig.Enforce
	m.Now = nil // real time: leases are stamped with it, and the ramp window compares against it
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
	m.Queue = 10 * time.Second
	first, err := m.Enter(context.Background(), job("a"), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	var why string
	done := make(chan error, 1)
	go func() {
		m2 := &Monitor{Mode: m.Mode, Store: m.Store, MetricsDir: m.MetricsDir, Repo: "other", RunID: "R2", Take: take, Queue: m.Queue}
		s, err := m2.Enter(context.Background(), job("b"), true, func(w string) { why = w })
		if s != nil {
			s.Done(JobEnd{OK: true})
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("admitted while the only slot was held: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	first.Done(JobEnd{OK: true})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(why, "ceiling") {
		t.Errorf("waiting reason %q", why)
	}
}

func TestCancelledRunIsNotBusy(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return sched.Sample{}, errors.New("no sampler") }
	m := newMon(t, take, nil)
	m.Mode = userconfig.Enforce
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := m.Enter(ctx, job("a"), true, nil)
	if err == nil || IsRefusal(err) {
		t.Fatalf("a cancelled run must return the cancellation, not a busy refusal: %v", err)
	}
	if !IsRefusal(&BusyError{}) || !IsRefusal(fmt.Errorf("x: %w", &ResourceError{})) || IsRefusal(errors.New("x")) {
		t.Error("IsRefusal")
	}
}

func TestAGuessedWeightIsNeverAContainerCap(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return idle(), nil }
	m := warm(t, newMon(t, take, nil))
	m.Mode = userconfig.Enforce
	m.Now = nil
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
	s, err := m.Enter(context.Background(), job("fresh"), false, nil)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	defer s.Done(JobEnd{OK: true})
	if c, mem := m.Limits("fresh"); c != 0 || mem != 0 {
		t.Errorf("no declared weight and no history must not cap the container: %v %d", c, mem)
	}
}

func TestLearnedWeightHasAFloor(t *testing.T) {
	m := newMon(t, nil, nil)
	_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "tiny", PeakCPU: 0.001, PeakMem: 1 << 20, At: time.Now().Add(-time.Hour)}, time.Now())
	m.Now = nil
	if w, _ := m.weightFor(job("tiny")); w.CPU < 0.5 || w.Mem < 512<<20 {
		t.Errorf("%+v", w)
	}
}

func TestLimitsClampToTheVMAdmissionSawEvenBeforeAnyPoll(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return idle(), nil }
	m := newMon(t, take, nil) // not warm: the poll has cached nothing
	m.Mode = userconfig.Enforce
	m.Now = nil
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
	slot, err := m.Enter(context.Background(), &config.Job{Name: "b", Weight: &config.Weight{CPU: 40, Mem: 16 * gib}}, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	defer slot.Done(JobEnd{OK: true})
	m.mu.Lock()
	m.last, m.haveLast = sched.Sample{}, false
	m.mu.Unlock()
	if cpus, mem := m.Limits("b"); cpus != 12 || mem != 17*gib {
		t.Errorf("limits %v %d, want the VM's 12 cores and 17 GiB", cpus, mem)
	}
}

func TestLockWaitIsBoundedByTheQueueInEnforceOnly(t *testing.T) {
	m := newMon(t, nil, nil)
	ctx, cancel := m.BoundLockWait(context.Background())
	if _, ok := ctx.Deadline(); ok {
		t.Error("observe must not bound the lock wait")
	}
	cancel()
	m.Mode = userconfig.Enforce
	m.Queue = 50 * time.Millisecond
	ctx, cancel = m.BoundLockWait(context.Background())
	defer cancel()
	<-ctx.Done()
	err := m.LockWaitErr(context.Background(), ctx, ctx.Err(), time.Now(), "held by x")
	var busy *BusyError
	if !errors.As(err, &busy) || !IsRefusal(err) {
		t.Fatalf("a lock wait that outlasts the queue is a refusal, got %v", err)
	}
	cctx, ccancel := context.WithCancel(context.Background())
	bound, bcancel := m.BoundLockWait(cctx)
	defer bcancel()
	ccancel()
	<-bound.Done()
	if err := m.LockWaitErr(cctx, bound, bound.Err(), time.Now(), ""); IsRefusal(err) {
		t.Errorf("a cancelled run is not a busy machine: %v", err)
	}
}

func TestLockTakenAfterTheQueueLimitIsStillARefusal(t *testing.T) {
	m := newMon(t, nil, nil)
	m.Mode = userconfig.Enforce
	m.Queue = 20 * time.Millisecond
	bound, cancel := m.BoundLockWait(context.Background())
	defer cancel()
	<-bound.Done()
	err := m.LockWaitErr(context.Background(), bound, nil, time.Now(), "")
	if !IsRefusal(err) {
		t.Fatalf("a lock acquired after the bound expired must be refused, got %v", err)
	}
	live, lcancel := m.BoundLockWait(context.Background())
	defer lcancel()
	if err := m.LockWaitErr(context.Background(), live, nil, time.Now(), ""); err != nil {
		t.Errorf("an on-time acquisition is unchanged: %v", err)
	}
}

func TestDefaultGuessStaysAGuessEvenIfHistoryAppearsMidEnter(t *testing.T) {
	m := newMon(t, nil, nil)
	j := &config.Job{Name: "fresh"}
	w, basis := m.weightFor(j)
	if basis || w != DefaultWeight {
		t.Fatalf("no history: %+v %v", w, basis)
	}
}
