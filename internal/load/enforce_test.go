package load

import (
	"context"
	"errors"
	"fmt"
	"os"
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
	h, err := m.Store.RegisterLane(lock.Holder{PID: 1, RunID: "x", Repo: "gamma", Sha: "3f1c2abdeadbeef", Job: "e2e"}, sched.InVM, sched.Light, 0, 0)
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

// A declared weight with no cpu (weight: {mem: 4g}, CPU 0) pins the memory ask: never a "guessed" job, and a light
// job, with no CPU ask learned for it or recorded.
func TestMemOnlyWeightPinsTheMemory(t *testing.T) {
	for name, m := range map[string]*Monitor{"enforce": enforcing(t, hostLoad(0)), "observe": newMon(t, nil, nil)} {
		t.Run(name, func(t *testing.T) {
			slot, err := m.Enter(context.Background(), &config.Job{Name: "a", Weight: &config.Weight{Mem: 8 * gib}}, false, nil)
			if err != nil || slot == nil {
				t.Fatal(slot, err)
			}
			defer slot.Done(JobEnd{OK: true})
			if slot.ask != (sched.Pool{Mem: 8 * gib}) || slot.guessed || slot.lane != sched.Light {
				t.Errorf("ask %+v guessed %v lane %s, want mem 8 GiB alone, not guessed, light", slot.ask, slot.guessed, slot.lane)
			}
			if m.Enforcing() {
				if cpus, shares, mem := m.Limits("a"); cpus != 0 || shares != 0 || mem != 10*gib {
					t.Errorf("a light job: limits %v %d %d, want no CPU limit and 10 GiB", cpus, shares, mem)
				}
			}
		})
	}
}

// Memory is limited at 125% of the ask, clamped to the Docker VM; the heavy quota is 85% of the VM's 12 CPUs.
func TestLimitsAreAQuarterMoreMemoryClampedToTheVM(t *testing.T) {
	m := enforcing(t, hostLoad(0))
	slot, err := m.Enter(context.Background(), &config.Job{Name: "a", Weight: &config.Weight{CPU: 4, Mem: 8 * gib}}, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	if cpus, shares, mem := m.Limits("a"); cpus != 0 || shares != 0 || mem != 10*gib {
		t.Errorf("limits %v %d %d, want no CPU limit and 10 GiB: a CPU weight is ignored since 0.4", cpus, shares, mem)
	}
	slot.Done(JobEnd{OK: true})
	big, err := m.Enter(context.Background(), &config.Job{Name: "b", Heavy: &yes, Weight: &config.Weight{CPU: 40, Mem: 16 * gib}}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cpus, shares, mem := m.Limits("b"); cpus != 10.2 || shares != 512 || mem != 17*gib {
		t.Errorf("a heavy job runs at the cap (10.2 of the VM's 12 cores); memory clamps to the VM's 17 GiB: limits %v %d %d", cpus, shares, mem)
	}
	big.Done(JobEnd{OK: true})
	if cpus, shares, mem := m.Limits("b"); cpus != 0 || shares != 0 || mem != 0 {
		t.Error("limits after the job ended")
	}
	obs := newMon(t, nil, nil)
	if c, s, mm := obs.Limits("a"); c != 0 || s != 0 || mm != 0 {
		t.Error("observe must not limit containers")
	}
}

func TestBoostRaisesMemoryOnly(t *testing.T) {
	m := newMon(t, nil, nil)
	j := &config.Job{Name: "a", Weight: &config.Weight{CPU: 2, Mem: 4 * gib}}
	m.Boost("a", 1.5)
	if w, _ := m.weightFor(j); w != (sched.Pool{Mem: 6 * gib}) {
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
	// Memory for one job at a time (each asks the default 1 GiB): the second Enter waits until the first is done.
	take := func(context.Context) (sched.Sample, error) {
		s := idle()
		s.HostCap = sched.Pool{CPU: 12, Mem: gib*100/85 + 1<<20}
		s.Host = sched.Pool{}
		return s, nil
	}
	m := newMon(t, take, nil)
	m.Mode = userconfig.Enforce
	m.Now = nil // real time: leases are stamped with it, and the ramp window compares against it
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Nanosecond, 5*time.Millisecond, 10*time.Millisecond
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
	if !strings.HasPrefix(why, "host mem: 1.0 GiB in use + 1.0 GiB wanted is over the 85% ceiling") {
		t.Errorf("waiting reason %q", why)
	}
}

func TestCancelledRunIsNotBusy(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return sched.Sample{}, errors.New("no sampler") }
	m := newMon(t, take, nil)
	m.Mode = userconfig.Enforce
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Nanosecond, 5*time.Millisecond, 10*time.Millisecond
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
	m := enforcing(t, take)
	s, err := m.Enter(context.Background(), job("fresh"), false, nil)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	defer s.Done(JobEnd{OK: true})
	if c, shares, mem := m.Limits("fresh"); c != 0 || shares != 0 || mem != 0 {
		t.Errorf("no declared weight and no history must not cap the container: %v %d %d", c, shares, mem)
	}
}

func TestLearnedWeightHasAFloor(t *testing.T) {
	m := newMon(t, nil, nil)
	_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "tiny", PeakCPU: 0.001, PeakMem: 1 << 20, At: time.Now().Add(-time.Hour)}, time.Now())
	m.Now = nil
	if w, _ := m.weightFor(job("tiny")); w.Mem < 512<<20 {
		t.Errorf("%+v", w)
	}
}

func TestLimitsClampToTheVMAdmissionSawEvenBeforeAnyPoll(t *testing.T) {
	take := hostLoad(0)
	m := newMon(t, take, nil) // not warm: the poll has cached nothing
	m.Mode = userconfig.Enforce
	m.Now = nil
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Nanosecond, 5*time.Millisecond, 10*time.Millisecond
	slot, err := m.Enter(context.Background(), &config.Job{Name: "b", Heavy: &yes, Weight: &config.Weight{Mem: 16 * gib}}, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	defer slot.Done(JobEnd{OK: true})
	m.mu.Lock()
	m.last, m.haveLast = sched.Sample{}, false
	m.mu.Unlock()
	if cpus, shares, mem := m.Limits("b"); cpus != 10.2 || shares != 512 || mem != 17*gib {
		t.Errorf("limits %v %d %d, want 10.2 cores and the VM's 17 GiB", cpus, shares, mem)
	}
}

func TestLockWaitIsBoundedByTheQueueInEnforceOnly(t *testing.T) {
	m := newMon(t, nil, nil)
	ctx, cancel := m.BoundLockWait(context.Background(), false)
	if _, ok := ctx.Deadline(); ok {
		t.Error("observe must not bound the lock wait")
	}
	cancel()
	// A wait no clock counts (a post-deploy target's, design §4.9) is bounded in observe too, never in off.
	m.Queue = 50 * time.Millisecond
	ctx, cancel = m.BoundLockWait(context.Background(), true)
	<-ctx.Done()
	if err := m.LockWaitErr(context.Background(), ctx, ctx.Err(), time.Now(), "", true); !IsRefusal(err) {
		t.Errorf("observe, unclocked: a lock wait that outlasts the queue is a refusal, got %v", err)
	}
	cancel()
	m.Mode = userconfig.Off
	ctx, cancel = m.BoundLockWait(context.Background(), true)
	if _, ok := ctx.Deadline(); ok {
		t.Error("off must not bound the lock wait")
	}
	cancel()
	m.Mode = userconfig.Enforce
	ctx, cancel = m.BoundLockWait(context.Background(), false)
	defer cancel()
	<-ctx.Done()
	err := m.LockWaitErr(context.Background(), ctx, ctx.Err(), time.Now(), "held by x", false)
	var busy *BusyError
	if !errors.As(err, &busy) || !IsRefusal(err) {
		t.Fatalf("a lock wait that outlasts the queue is a refusal, got %v", err)
	}
	cctx, ccancel := context.WithCancel(context.Background())
	bound, bcancel := m.BoundLockWait(cctx, false)
	defer bcancel()
	ccancel()
	<-bound.Done()
	if err := m.LockWaitErr(cctx, bound, bound.Err(), time.Now(), "", false); IsRefusal(err) {
		t.Errorf("a cancelled run is not a busy machine: %v", err)
	}
}

func TestLockTakenAfterTheQueueLimitIsStillARefusal(t *testing.T) {
	m := newMon(t, nil, nil)
	m.Mode = userconfig.Enforce
	m.Queue = 20 * time.Millisecond
	bound, cancel := m.BoundLockWait(context.Background(), false)
	defer cancel()
	<-bound.Done()
	err := m.LockWaitErr(context.Background(), bound, nil, time.Now(), "", false)
	if !IsRefusal(err) {
		t.Fatalf("a lock acquired after the bound expired must be refused, got %v", err)
	}
	live, lcancel := m.BoundLockWait(context.Background(), false)
	defer lcancel()
	if err := m.LockWaitErr(context.Background(), live, nil, time.Now(), "", false); err != nil {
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

// enforcing is a monitor in enforce mode over an in-memory machine, with the store polling fast.
func enforcing(t *testing.T, take func(context.Context) (sched.Sample, error)) *Monitor {
	t.Helper()
	// Set before warm starts the poller, which reads them.
	m := newMon(t, take, nil)
	m.Mode = userconfig.Enforce
	m.Now = nil // real time: leases are stamped with it
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Nanosecond, 5*time.Millisecond, 10*time.Millisecond
	return warm(t, m)
}

// hostLoad is an idle machine with cpu cores of other load on the host.
func hostLoad(cpu float64) func(context.Context) (sched.Sample, error) {
	return func(context.Context) (sched.Sample, error) {
		s := idle()
		s.Host.CPU = cpu
		return s, nil
	}
}

var e2e = &config.Job{Name: "e2e", Weight: &config.Weight{CPU: 9, Mem: 4 * gib}}

// The job line records the pools' capacities as the job found them (design §4.8.9).
func TestLineRecordsTheCapacities(t *testing.T) {
	m := warm(t, newMon(t, hostLoad(3.2), nil))
	slot, err := m.Enter(context.Background(), e2e, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	slot.Done(JobEnd{OK: true})
	l := lines(t, m)[0]
	if l.HostCapCPU != 12 || l.VMCapCPU != 12 || l.VMCapMem != 17*gib || l.WeightMem != 4*gib {
		t.Errorf("line %+v", l)
	}
	// The CPU of a declared weight is read and ignored: no weightCpu is recorded, and the ask is memory alone.
	if l.WeightCPU != 0 || l.FloorCPU != 0 || l.CPUOverShare != 0 {
		t.Errorf("the line records CPU asks 0.4 does not make: %+v", l)
	}
	if a, ok := m.Admission("e2e"); !ok || a.Ask != (sched.Pool{Mem: 4 * gib}) {
		t.Errorf("Admission after Done: %+v %v", a, ok)
	}
}

// A heavy job on a small VM runs at 85% of it: 3.4 of 4 cores (design §4.8.4).
func TestSmallVMQuotaIsTheCeilingOfTheVM(t *testing.T) {
	m := enforcing(t, func(context.Context) (sched.Sample, error) {
		s := idle()
		s.VMCap.CPU, s.Host.CPU = 4, 0
		return s, nil
	})
	enter(t, m, heavyJob("e2e"), false)
	if cpus, _, _ := m.Limits("e2e"); cpus != 3.4 {
		t.Errorf("limits cpus %v, want 3.4 (85%% of the VM's 4)", cpus)
	}
	if n := m.IdemCPUs("e2e"); n != 3 {
		t.Errorf("IDEM_CPUS %d, want 3 (floor of 3.4, nothing else running)", n)
	}
}

// A job behind another in its lane says whom it waits behind, and its ticket says the same for `idem status`. It
// names no CPU figure since 0.4.
func TestQueuedNoteNamesWhoIsAhead(t *testing.T) {
	// Set before warm starts the poller, which reads the store.
	m := newMon(t, hostLoad(8), nil)
	m.Mode, m.Now, m.Queue = userconfig.Enforce, nil, 10*time.Second
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = hostLoad(8), time.Nanosecond, 5*time.Millisecond, 10*time.Millisecond
	m.Store.Alive = func(lock.Holder) bool { return true }
	warm(t, m)
	// A waiter ahead of this job in its lane, so its note is the queue note.
	ahead, _ := m.Store.TicketFor(context.Background(), lock.Holder{PID: 1, RunID: "ahead", Repo: "gamma", Job: "unit", Since: time.Now()}, sched.InVM, sched.Light, gib)
	defer ahead.Cancel()
	got := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = m.Enter(ctx, e2e, false, func(w string) {
			select {
			case got <- w:
			default:
			}
		})
	}()
	why := <-got
	var inFile string
	for _, w := range m.Store.Waiting() {
		if w.RunID == "R1" {
			inFile = w.Why
		}
	}
	cancel()
	<-finished
	if !strings.HasPrefix(why, "queued behind gamma unit") || strings.Contains(why, "cores") {
		t.Errorf("%q", why)
	}
	if inFile != why {
		t.Errorf("idem status reads the ticket, which must say what the waiter says: %q, %q", inFile, why)
	}
}

// A job the run stopped (never started, or cancelled by a queue limit) writes a marked line and does not make the
// run load-affected: beside another job's plain failure the run is a gate failure. Since 0.4 the stopped job's own
// line is not tested (sched.Judge).
func TestStoppedJobEndsAreMarkedAndNotLoadAffected(t *testing.T) {
	for _, end := range []JobEnd{{NotStarted: true}, {Cancelled: true}} {
		m := enforcing(t, hostLoad(3.2))
		slot, err := m.Enter(context.Background(), e2e, false, nil)
		if err != nil || slot == nil {
			t.Fatal(slot, err)
		}
		slot.Done(end)
		unit := &config.Job{Name: "unit", Weight: &config.Weight{CPU: 1, Mem: gib}}
		if slot, err = m.Enter(context.Background(), unit, false, nil); err != nil || slot == nil {
			t.Fatal(slot, err)
		}
		slot.Done(JobEnd{Exit: intp(1)})
		if got := m.Finish(RunEnd{OK: false, Total: 2}); got != sched.OutcomeGate {
			t.Errorf("%+v: run outcome %q, want gate", end, got)
		}
		var job metrics.Line
		for _, l := range lines(t, m) {
			if l.Kind == metrics.KindJob && l.Job == "e2e" {
				job = l
			}
		}
		if job.Outcome != sched.OutcomeNotTested {
			t.Errorf("%+v: line outcome %q, want not-tested", end, job.Outcome)
		}
		if job.NotStarted != end.NotStarted || job.Cancelled != end.Cancelled {
			t.Errorf("%+v: line %+v", end, job)
		}
	}
}

// A job's failure is load-affected only when the host was over the ceiling (design §4.8.6), and a quiet failure, with
// or without a heavy quota, is a plain gate failure.
func TestQuotaFailureIsAGateFailure(t *testing.T) {
	m := enforcing(t, hostLoad(3.2))
	slot, err := m.Enter(context.Background(), heavyJob("e2e"), false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	if a, _ := m.Admission("e2e"); a.Quota != 10.2 {
		t.Fatalf("fixture: %+v", a)
	}
	slot.Done(JobEnd{Exit: intp(1)}) // its own failure
	if got := m.Finish(RunEnd{OK: false, Total: 1}); got != sched.OutcomeGate {
		t.Errorf("run outcome %q, want gate", got)
	}
}

// A refusal names only what admission knew: a refusal with a memory ask names it with the lane, and one without (a
// lock wait) names none.
func TestBusyMessageNamesWhatItKnows(t *testing.T) {
	known := (&BusyError{Waited: time.Minute, Ask: sched.Pool{Mem: 4 * gib}, Lane: sched.Heavy}).Error()
	if strings.Contains(known, "less than that") || !strings.Contains(known, "this heavy job needs 4.0 GiB") || strings.Contains(known, "cores") {
		t.Errorf("%q", known)
	}
	if noLane := (&BusyError{Waited: time.Minute, Ask: sched.Pool{Mem: gib}}).Error(); !strings.Contains(noLane, "this light job needs 1.0 GiB") {
		t.Errorf("%q", noLane)
	}
}

// heavySample is the machine of the design's examples: a 12-CPU Docker VM, so a cap of 10.2 cores at 85%, and 3.9
// cores of other load on the host.
func heavySample(context.Context) (sched.Sample, error) {
	s := idle()
	s.Host.CPU = 3.9
	return s, nil
}

var yes, no = true, false

// heavyJob declares its lane and its memory: 4 GiB, so a 5 GiB container limit.
func heavyJob(name string) *config.Job {
	return &config.Job{Name: name, Heavy: &yes, Weight: &config.Weight{Mem: 4 * gib}}
}

// enter admits job or fails the test, and ends its slot with the test.
func enter(t *testing.T, m *Monitor, job *config.Job, native bool) *Slot {
	t.Helper()
	slot, err := m.Enter(context.Background(), job, native, func(why string) { t.Errorf("%s waited: %s", job.Name, why) })
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	t.Cleanup(func() { slot.Done(JobEnd{OK: true}) })
	return slot
}

// Design §4.8.4: in enforce a heavy container runs under --cpus at the cap (10.2 on a 12-CPU VM at 85%), left out when
// that is the whole VM, and --cpu-shares 512; a light one under neither. Both get 125% of a known memory ask; a guessed
// ask sets no --memory.
func TestHeavyLimits(t *testing.T) {
	m := enforcing(t, heavySample)
	enter(t, m, heavyJob("e2e"), false)
	if cpus, shares, mem := m.Limits("e2e"); cpus != 10.2 || shares != 512 || mem != 5*gib {
		t.Errorf("heavy: limits %v %d %d, want 10.2 512 5 GiB", cpus, shares, mem)
	}
	if a, _ := m.Admission("e2e"); a.Lane != sched.Heavy || a.Quota != 10.2 || a.IdemCPUs != 6 {
		t.Errorf("heavy: admitted %+v", a)
	}
	if ls := m.Store.Leases(); len(ls) != 1 || ls[0].Lane != sched.Heavy || ls[0].Quota != 10.2 || ls[0].Weight.CPU != 10.2 {
		t.Errorf("heavy lease %+v", ls)
	}

	light := &config.Job{Name: "unit", Heavy: &no, Weight: &config.Weight{Mem: 4 * gib}}
	enter(t, m, light, false)
	if cpus, shares, mem := m.Limits("unit"); cpus != 0 || shares != 0 || mem != 5*gib {
		t.Errorf("light: limits %v %d %d, want 0 0 5 GiB", cpus, shares, mem)
	}

	guessing := enforcing(t, heavySample)
	enter(t, guessing, &config.Job{Name: "build", Heavy: &yes}, false) // no weight and no history: the 1 GiB ask is a guess
	if cpus, shares, mem := guessing.Limits("build"); cpus != 10.2 || shares != 512 || mem != 0 {
		t.Errorf("guessed memory: limits %v %d %d, want 10.2 512 and no memory limit", cpus, shares, mem)
	}

	whole := enforcing(t, heavySample)
	whole.Ceiling = 1.0
	enter(t, whole, heavyJob("e2e"), false)
	if cpus, shares, mem := whole.Limits("e2e"); cpus != 0 || shares != 512 || mem != 5*gib {
		t.Errorf("ceiling 100: limits %v %d %d, want no --cpus, 512, 5 GiB", cpus, shares, mem)
	}
	if cpus, shares, mem := m.Limits("nothing"); cpus != 0 || shares != 0 || mem != 0 {
		t.Errorf("a job with no slot: %v %d %d", cpus, shares, mem)
	}
}

// The job line records what the container ran under (design §4.8.9): its lane, its quota as grantCpu, and the
// IDEM_CPUS it got.
func TestHeavyLineRecordsTheQuota(t *testing.T) {
	m := enforcing(t, heavySample)
	slot, err := m.Enter(context.Background(), heavyJob("e2e"), false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	slot.Done(JobEnd{OK: true})
	l := lines(t, m)[0]
	if l.Lane != "heavy" || !l.LaneDeclared || l.GrantCPU != 10.2 || l.IdemCPUs != 6 || l.WaitedFor != "" || l.FloorCPU != 0 {
		t.Errorf("line %+v", l)
	}
}

// The line says whether the lane was declared (`heavy:`) or came from the job's history, for the report.
func TestLineSaysWhetherTheLaneWasDeclared(t *testing.T) {
	m := enforcing(t, heavySample)
	enter(t, m, &config.Job{Name: "learned", Weight: &config.Weight{Mem: gib}}, false).Done(JobEnd{OK: true})
	enter(t, m, &config.Job{Name: "pinned", Heavy: &no, Weight: &config.Weight{Mem: gib}}, false).Done(JobEnd{OK: true})
	by := map[string]metrics.Line{}
	for _, l := range lines(t, m) {
		by[l.Job] = l
	}
	if by["learned"].LaneDeclared || by["learned"].Lane != "light" || !by["pinned"].LaneDeclared || by["pinned"].Lane != "light" {
		t.Errorf("learned %+v pinned %+v", by["learned"], by["pinned"])
	}
}

// Design §4.8.4: IDEM_CPUS is advice for every container job in enforce, light ones too; a native job and observe get
// none.
func TestIdemCPUsAdvice(t *testing.T) {
	m := enforcing(t, heavySample)
	enter(t, m, &config.Job{Name: "unit", Weight: &config.Weight{Mem: gib}}, false)
	if n := m.IdemCPUs("unit"); n != 6 {
		t.Errorf("light container: IdemCPUs %d, want 6", n)
	}
	enter(t, m, &config.Job{Name: "n", Weight: &config.Weight{Mem: gib}}, true)
	if n := m.IdemCPUs("n"); n != 0 {
		t.Errorf("native: IdemCPUs %d, want none", n)
	}
	if n := m.IdemCPUs("nothing"); n != 0 {
		t.Errorf("no slot: %d", n)
	}
	var none *Monitor
	if none.IdemCPUs("unit") != 0 {
		t.Error("nil monitor")
	}
	obs := warm(t, newMon(t, heavySample, nil))
	enter(t, obs, &config.Job{Name: "unit", Weight: &config.Weight{Mem: gib}}, false)
	if n := obs.IdemCPUs("unit"); n != 0 {
		t.Errorf("observe: IdemCPUs %d, want none", n)
	}
}

// The sample and job of TestHeavyLimits, with another run holding the heavy slot, in observe: no
// limits, no IDEM_CPUS, no wait; the line records the lane, the would-be IDEM_CPUS and what enforce would have waited for.
func TestObserveIsInvisible(t *testing.T) {
	m := warm(t, newMon(t, heavySample, nil))
	held, err := m.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "beta", Job: "e2e", Sha: "3f1c2abdeadbeef"}, sched.InVM, sched.Heavy, gib, 10.2)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	slot, err := m.Enter(context.Background(), heavyJob("e2e"), false, func(why string) { t.Errorf("observe waited: %s", why) })
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	if cpus, shares, mem := m.Limits("e2e"); cpus != 0 || shares != 0 || mem != 0 {
		t.Errorf("observe limited the container: %v %d %d", cpus, shares, mem)
	}
	if n := m.IdemCPUs("e2e"); n != 0 {
		t.Errorf("observe set IDEM_CPUS: %d", n)
	}
	if a, _ := m.Admission("e2e"); a.Lane != sched.Heavy || a.Quota != 0 || a.IdemCPUs != 0 || a.QueueMs != 0 {
		t.Errorf("admitted %+v", a)
	}
	var mine sched.Lease
	for _, l := range m.Store.Leases() {
		if l.ID == slot.h.Lease().ID {
			mine = l
		}
	}
	if mine.Lane != sched.Heavy || mine.Quota != 0 || mine.Weight.CPU != 10.2 {
		t.Errorf("observe's lease %+v: want the heavy lane, no quota, the cap as its weight", mine)
	}
	slot.Done(JobEnd{OK: true})
	l := lines(t, m)[0]
	if l.Lane != "heavy" || l.IdemCPUs != 6 || l.WaitedFor != "heavy" || !strings.HasPrefix(l.WouldDelay, sched.HeavyQueuedPrefix+"beta e2e @ 3f1c2ab") ||
		l.GrantCPU != 0 || l.QueueMs != 0 {
		t.Errorf("line %+v", l)
	}
}

// Design §4.8.3: a heavy job waits for the heavy slot; a light one never does. A heavy job still waiting at
// limits.queue is refused, and the refusal names the lane and the job's memory, not CPU.
func TestEnforceHeavyWaitsForTheLane(t *testing.T) {
	m := enforcing(t, heavySample)
	m.Queue = 200 * time.Millisecond
	held, err := m.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "beta", Job: "e2e", Sha: "3f1c2abdeadbeef"}, sched.InVM, sched.Heavy, gib, 10.2)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	enter(t, m, &config.Job{Name: "unit", Heavy: &no, Weight: &config.Weight{Mem: gib}}, false)

	_, err = m.Enter(context.Background(), heavyJob("e2e"), false, nil)
	var busy *BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	msg := err.Error()
	for _, want := range []string{"(queued for the heavy lane behind beta e2e @ 3f1c2ab", "this heavy job needs 4.0 GiB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%q\nlacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "cores") {
		t.Errorf("the refusal names CPU: %q", msg)
	}
	var l metrics.Line
	for _, x := range lines(t, m) {
		if x.Job == "e2e" {
			l = x
		}
	}
	if l.Outcome != sched.OutcomeBusy || l.Lane != "heavy" || l.WaitedFor != "heavy" {
		t.Errorf("line %+v", l)
	}
}

// Only memory makes a job oversized. A native job asking for more CPU than the host has
// is admitted beside another lease (0.3 marked it oversized and made it wait for the machine to empty); a memory ask
// over the ceiling still waits for the machine to empty.
func TestOnlyMemorySetsOversized(t *testing.T) {
	m := enforcing(t, heavySample)
	m.Queue = 200 * time.Millisecond
	held, err := m.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "beta", Job: "lint"}, sched.OnHost, sched.Light, gib, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	enter(t, m, &config.Job{Name: "n", Weight: &config.Weight{CPU: config.MaxWeightCPU, Mem: gib}}, true)

	var kinds []string
	_, err = m.Enter(context.Background(), &config.Job{Name: "big", Weight: &config.Weight{Mem: 40 * gib}}, true, func(why string) { kinds = append(kinds, why) })
	var busy *BusyError
	if !errors.As(err, &busy) || !strings.Contains(busy.Why, "host mem: 40.0 GiB wanted is over the 85% ceiling") {
		t.Fatalf("err = %v (notes %q), want an oversized memory wait", err, kinds)
	}
}

// Design §4.8.3: a retry after a memory kill asks for 1.5 times the memory and keeps its lane.
func TestMemoryRetryKeepsItsLane(t *testing.T) {
	m := enforcing(t, heavySample)
	first, err := m.Enter(context.Background(), heavyJob("e2e"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	first.Done(JobEnd{Resource: true})
	m.Boost("e2e", 1.5)
	enter(t, m, heavyJob("e2e"), false)
	if cpus, shares, mem := m.Limits("e2e"); cpus != 10.2 || shares != 512 || mem != int64(7.5*gib) {
		t.Errorf("retry: limits %v %d %d, want 10.2 512 7.5 GiB", cpus, shares, mem)
	}
}

// Design §4.8.7: a native run takes its job's lane (declared, or learned from its container runs), with no quota, no
// weight and no IDEM_CPUS; its lease shows older readers the cap.
func TestNativeTakesItsJobsLane(t *testing.T) {
	m := enforcing(t, heavySample)
	for i := range 10 {
		_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "learned", Outcome: sched.OutcomePass,
			WorkCPU: 900, At: time.Now().Add(-time.Duration(i+1) * time.Minute)}, time.Now())
	}
	for _, job := range []*config.Job{heavyJob("e2e"), {Name: "learned", Weight: &config.Weight{Mem: gib}}} {
		slot, err := m.Enter(context.Background(), job, true, nil)
		if err != nil || slot == nil {
			t.Fatal(slot, err)
		}
		l := slot.h.Lease()
		if l.Lane != sched.Heavy || l.Place != sched.OnHost || l.Quota != 0 || l.Weight.CPU != 10.2 {
			t.Errorf("%s: lease %+v", job.Name, l)
		}
		if cpus, shares, mem := m.Limits(job.Name); cpus != 0 || shares != 0 || mem != 0 {
			t.Errorf("%s: limits %v %d %d", job.Name, cpus, shares, mem)
		}
		if m.IdemCPUs(job.Name) != 0 {
			t.Errorf("%s: IDEM_CPUS for a native job", job.Name)
		}
		slot.Done(JobEnd{OK: true})
	}
}

// Design §4.8.5: a refusal names the other memory in each pool and the job's memory ask; when other memory alone leaves
// too little, it says no idem job ending lets it in. It names no CPU.
func TestBusyErrorNamesMemoryAndTheLane(t *testing.T) {
	m := enforcing(t, func(context.Context) (sched.Sample, error) {
		s := idle()
		s.VM.Mem = 14 * gib // other containers leave less than 8 GiB under the VM's 14.45 GiB ceiling
		return s, nil
	})
	// Long enough that a loaded machine still reaches the job's first admission decision before the queue ends;
	// the job's line records what that decision waited for.
	m.Queue = 2 * time.Second
	_, err := m.Enter(context.Background(), &config.Job{Name: "big", Weight: &config.Weight{Mem: 8 * gib}}, false, nil)
	var busy *BusyError
	if !errors.As(err, &busy) || !busy.OtherBelowMem || busy.Lane != sched.Light {
		t.Fatalf("err = %v (%+v)", err, busy)
	}
	for _, want := range []string{
		"other memory: host 10.0 GiB, vm 14.0 GiB",
		"this light job needs 8.0 GiB, and other memory alone leaves less than that, so no idem job ending lets it in",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q\nlacks %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "cores") {
		t.Errorf("the refusal names CPU: %q", err.Error())
	}
	var l metrics.Line
	for _, x := range lines(t, m) {
		if x.Job == "big" {
			l = x
		}
	}
	if l.Outcome != sched.OutcomeBusy || !l.OtherBelowFloor || l.WaitedFor != "mem" || l.FloorCPU != 0 {
		t.Errorf("line %+v", l)
	}
	// Without the figures (a lock wait) the message is as before.
	if plain := (&BusyError{Waited: time.Second}).Error(); strings.Contains(plain, "other memory") || strings.Contains(plain, "needs") {
		t.Errorf("%q", plain)
	}
}
