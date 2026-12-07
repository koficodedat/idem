package load

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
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

// A declared weight with no cpu (weight: {mem: 4g}, CPU 0) pins the memory ask and takes its CPU ask from history or
// the default: never a zero ask, a zero --cpus or a "guessed" job.
func TestMemOnlyWeightKeepsACPUAsk(t *testing.T) {
	for name, m := range map[string]*Monitor{"enforce": enforcing(t, hostLoad(0)), "observe": newMon(t, nil, nil)} {
		t.Run(name, func(t *testing.T) {
			slot, err := m.Enter(context.Background(), &config.Job{Name: "a", Weight: &config.Weight{Mem: 8 * gib}}, false, nil)
			if err != nil || slot == nil {
				t.Fatal(slot, err)
			}
			defer slot.Done(JobEnd{OK: true})
			if slot.ask.CPU != DefaultWeight.CPU || slot.ask.Mem != 8*gib || slot.guessed {
				t.Errorf("ask %+v guessed %v, want cpu %v, mem 8 GiB, not guessed", slot.ask, slot.guessed, DefaultWeight.CPU)
			}
			if m.Enforcing() {
				if cpus, mem := m.Limits("a"); cpus <= 0 || mem != 10*gib {
					t.Errorf("limits %v %d, want a positive CPU limit and 10 GiB", cpus, mem)
				}
			}
		})
	}
}

func TestLimitsAreTheGrantAndAQuarterMoreMemoryClampedToTheVM(t *testing.T) {
	m := enforcing(t, hostLoad(0))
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
	if cpus, mem := m.Limits("b"); cpus != 10.2 || mem != 17*gib {
		t.Errorf("a 40-core ask is granted the ceiling (10.2 of the VM's 12 cores); memory clamps to the VM's 17 GiB: limits %v %d", cpus, mem)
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
	if !strings.Contains(why, "cores free, needs 1.0") {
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
	take := hostLoad(0)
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
	if cpus, mem := m.Limits("b"); cpus != 10.2 || mem != 17*gib {
		t.Errorf("limits %v %d, want 10.2 cores and the VM's 17 GiB", cpus, mem)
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
	m := warm(t, newMon(t, take, nil))
	m.Mode = userconfig.Enforce
	m.Now = nil // real time: leases are stamped with it
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = take, time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
	return m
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

func TestLimitsUseTheGrant(t *testing.T) {
	m := enforcing(t, hostLoad(3.2)) // ceiling 10.2 cores, so 7.0 are free
	slot, err := m.Enter(context.Background(), e2e, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	done := false
	finish := func() {
		if !done {
			done = true
			slot.Done(JobEnd{OK: true})
		}
	}
	defer finish()
	if cpus, mem := m.Limits("e2e"); cpus != 7.0 || mem != 5*gib {
		t.Errorf("limits %v %d, want 7.0 cores and 5 GiB", cpus, mem)
	}
	if g := m.Grant("e2e"); g.CPU != 7.0 || g.Mem != 4*gib {
		t.Errorf("grant %+v", g)
	}
	a, ok := m.Admission("e2e")
	if !ok || !a.Reduced() || a.Ask.CPU != 9 || a.Grant.CPU != 7.0 || a.Floor != 2.25 || !a.Limited {
		t.Errorf("%+v %v", a, ok)
	}
	if ls := m.Store.Leases(); len(ls) != 1 || ls[0].Ask.CPU != 9 || ls[0].Grant.CPU != 7.0 {
		t.Errorf("lease %+v", ls)
	}
	finish()
	if l := lines(t, m)[0]; l.GrantCPU != 7.0 || l.WeightCPU != 9 || l.FloorCPU != 2.25 || l.WouldGrantCPU != 0 {
		t.Errorf("enforce records the grant, not a would-be one: %+v", l)
	}
}

func TestObserveRecordsTheGrantEnforceWouldGive(t *testing.T) {
	m := warm(t, newMon(t, hostLoad(3.2), nil))
	slot, err := m.Enter(context.Background(), e2e, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	if cpus, mem := m.Limits("e2e"); cpus != 0 || mem != 0 {
		t.Errorf("observe limited the container: %v %d", cpus, mem)
	}
	if a, _ := m.Admission("e2e"); a.Grant != a.Ask || a.Limited {
		t.Errorf("observe reduced the job: %+v", a)
	}
	if ls := m.Store.Leases(); ls[0].Grant.CPU != 9 {
		t.Errorf("observe counts the lease at its ask: %+v", ls[0])
	}
	slot.Done(JobEnd{OK: true})
	l := lines(t, m)[0]
	if l.WouldGrantCPU != 7.0 || l.GrantCPU != 0 || l.WeightCPU != 9 || l.FloorCPU != 2.25 {
		t.Errorf("%+v", l)
	}
	if a, ok := m.Admission("e2e"); !ok || a.Ask.CPU != 9 {
		t.Errorf("Admission after Done: %+v %v", a, ok)
	}
	if l.HostCapCPU != 12 || l.VMCapCPU != 12 || l.VMCapMem != 17*gib {
		t.Errorf("capacities: %+v", l)
	}
}

func TestNativeAskIsAllOrNothing(t *testing.T) {
	m := enforcing(t, hostLoad(3.2))
	m.Queue = 150 * time.Millisecond
	_, err := m.Enter(context.Background(), &config.Job{Name: "n", Weight: &config.Weight{CPU: 9, Mem: gib}}, true, nil)
	var busy *BusyError
	if !errors.As(err, &busy) || !strings.Contains(busy.Why, "needs 9.0") {
		t.Fatalf("a native job with 7 cores free must wait for its whole ask: %v", err)
	}
	obs := warm(t, newMon(t, hostLoad(3.2), nil))
	s, _ := obs.Enter(context.Background(), &config.Job{Name: "n", Weight: &config.Weight{CPU: 9, Mem: gib}}, true, nil)
	defer s.Done(JobEnd{OK: true})
	if a, _ := obs.Admission("n"); a.Grant != a.Ask || !a.Native {
		t.Errorf("%+v", a)
	}
}

func TestSmallVMGrantNeverExceedsTheVM(t *testing.T) {
	m := enforcing(t, func(context.Context) (sched.Sample, error) {
		s := idle()
		s.VMCap.CPU, s.Host.CPU = 4, 0
		return s, nil
	})
	slot, err := m.Enter(context.Background(), e2e, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	defer slot.Done(JobEnd{OK: true})
	if cpus, _ := m.Limits("e2e"); cpus <= 0 || cpus > 3.4+1e-9 {
		t.Errorf("limits cpus %v, want at most 3.4 (85%% of the VM's 4)", cpus)
	}
}

func TestMemoryRetryIsGrantedCPUAfresh(t *testing.T) {
	var cpu atomic.Uint64 // the host's other load in milli-cores
	cpu.Store(3200)
	m := enforcing(t, func(context.Context) (sched.Sample, error) {
		s := idle()
		s.Host.CPU = float64(cpu.Load()) / 1000
		return s, nil
	})
	first, err := m.Enter(context.Background(), e2e, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	c1, m1 := m.Limits("e2e")
	first.Done(JobEnd{Resource: true})
	cpu.Store(1000)
	m.Boost("e2e", 1.5)
	second, err := m.Enter(context.Background(), e2e, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Done(JobEnd{OK: true})
	c2, m2 := m.Limits("e2e")
	if c1 != 7.0 || c2 != 9 || m1 != 5*gib || m2 != int64(7.5*gib) {
		t.Errorf("first %v cores %d, retry %v cores %d", c1, m1, c2, m2)
	}
}

func TestQueuedNoteSaysWhatIsFree(t *testing.T) {
	m := enforcing(t, hostLoad(8))
	m.Queue = 10 * time.Second
	m.Store.Alive = func(lock.Holder) bool { return true }
	// A waiter ahead of this job, so its note is the queue note.
	ahead, _ := m.Store.Ticket(context.Background(), lock.Holder{PID: 1, RunID: "ahead", Repo: "gamma", Job: "unit", Since: time.Now()})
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
	for i := 0; i < 200 && !strings.Contains(inFile, "; 2.2 cores free"); i++ {
		for _, w := range m.Store.Waiting() {
			if w.RunID == "R1" {
				inFile = w.Why
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-finished
	if !strings.Contains(inFile, "; 2.2 cores free, needs at least 2.3") {
		t.Errorf("idem status reads the ticket, which must carry the free figure: %q", inFile)
	}
	if !strings.HasPrefix(why, "queued behind gamma unit") || !strings.Contains(why, "; 2.2 cores free, needs at least 2.3") {
		t.Errorf("%q", why)
	}
}

// A waiter behind another on a small VM (2 cores, ceiling 1.7) has no decision of its own, yet the floor its ticket
// carries, which `idem status --json` reads, is capped by the smaller pool as `idem load` caps it (design §4.8.3).
func TestQueuedTicketFloorIsCappedByTheSmallerPool(t *testing.T) {
	small := func(context.Context) (sched.Sample, error) { s := idle(); s.VMCap.CPU = 2; return s, nil }
	m := enforcing(t, small)
	m.Queue = 10 * time.Second
	m.Store.Alive = func(lock.Holder) bool { return true }
	ahead, _ := m.Store.Ticket(context.Background(), lock.Holder{PID: 1, RunID: "ahead", Repo: "gamma", Job: "unit", Since: time.Now()})
	defer ahead.Cancel()
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() { defer close(finished); _, _ = m.Enter(ctx, e2e, false, nil) }()
	var mine sched.Waiter
	for i := 0; i < 200 && mine.Why == ""; i++ {
		for _, w := range m.Store.Waiting() {
			if w.RunID == "R1" {
				mine = w
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-finished
	if !strings.HasPrefix(mine.Why, "queued behind gamma unit") {
		t.Fatalf("the job is not behind the other waiter: %+v", mine)
	}
	if math.Abs(mine.Floor-1.7) > 1e-9 {
		t.Errorf("ticket floor %v, want 1.7, the small VM's ceiling", mine.Floor)
	}
	sm, _ := small(context.Background())
	if f := cappedFloor(mine, sm, 85); math.Abs(f-mine.Floor) > 1e-9 {
		t.Errorf("idem load shows %v, idem status %v", f, mine.Floor)
	}
}

// Design §4.8.5: the refusal names the other load in each pool, the job's floor and its ask.
func TestBusyErrorNamesOtherLoadFloorAndAsk(t *testing.T) {
	m := enforcing(t, hostLoad(9)) // ceiling 10.2 cores: other load alone leaves 1.2, under e2e's floor of 2.25
	m.Queue = 100 * time.Millisecond
	_, err := m.Enter(context.Background(), e2e, false, nil)
	var busy *BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("err = %v", err)
	}
	if busy.Ask.CPU != 9 || busy.Floor != 2.25 || busy.OtherHost.CPU != 9 || busy.OtherHost.Mem != 10*gib || !busy.OtherBelowFloor {
		t.Errorf("%+v", busy)
	}
	for _, want := range []string{
		"other load: host 9.0 cores 10.0 GiB, vm 0.0 cores 0.0 GiB",
		"this job needs at least 2.3 cores (asks 9.0)",
		"other load alone leaves less than that",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q\nlacks %q", err.Error(), want)
		}
	}
	// The job's metrics line says so too, for the report (design §4.8.9).
	var l metrics.Line
	for _, x := range lines(t, m) {
		if x.Job == "e2e" {
			l = x
		}
	}
	if l.Outcome != sched.OutcomeBusy || l.FloorCPU != 2.25 || !l.OtherBelowFloor {
		t.Errorf("line %+v", l)
	}

	// Without the figures (a lock wait) the message is as before.
	plain := (&BusyError{Waited: time.Second}).Error()
	if strings.Contains(plain, "other load") || strings.Contains(plain, "needs at least") {
		t.Errorf("%q", plain)
	}
}

// Design §4.8.6: a job that fails with a reduced grant is load-affected whatever the host load; one that passes is
// a pass. The run's line says so too, and counts the jobs that never started.
func TestReducedGrantFailureIsLoadAffected(t *testing.T) {
	m := enforcing(t, hostLoad(3.2)) // ceiling 10.2 cores: e2e asks 9 and gets 7.0
	slot, err := m.Enter(context.Background(), e2e, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	if a, _ := m.Admission("e2e"); !a.Reduced() {
		t.Fatalf("fixture: %+v is not reduced", a)
	}
	slot.Done(JobEnd{Exit: intp(1)}) // its own failure
	m.Finish(RunEnd{OK: false, Total: 2, NotStarted: 1})
	var job, run metrics.Line
	for _, l := range lines(t, m) {
		if l.Kind == metrics.KindRun {
			run = l
		} else if l.Job == "e2e" {
			job = l
		}
	}
	if job.Outcome != sched.OutcomeLoadAffected || run.Outcome != sched.OutcomeLoadAffected || run.JobsNotStarted != 1 {
		t.Errorf("job %q, run %q with %d not started", job.Outcome, run.Outcome, run.JobsNotStarted)
	}
}

// A job the run stopped (never started, or cancelled by a queue limit) writes a marked line and does not make the
// run load-affected, even with a reduced grant: beside another job's plain failure the run is a gate failure. Since
// 0.4 the stopped job's own line is not tested (sched.Judge).
func TestStoppedJobEndsAreMarkedAndNotLoadAffected(t *testing.T) {
	for _, end := range []JobEnd{{NotStarted: true}, {Cancelled: true}} {
		m := enforcing(t, hostLoad(3.2))
		slot, err := m.Enter(context.Background(), e2e, false, nil)
		if err != nil || slot == nil {
			t.Fatal(slot, err)
		}
		if a, _ := m.Admission("e2e"); !a.Reduced() {
			t.Fatalf("fixture: %+v is not reduced", a)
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

// Design §4.8.3, §4.8.6: a guessed weight's container stays uncapped, so a grant below its ask limited nothing. Its
// failure is a plain gate failure, and it never started "with less than it asked for".
func TestUncappedGuessIsNotAReducedGrant(t *testing.T) {
	m := enforcing(t, func(context.Context) (sched.Sample, error) {
		s := idle()
		s.VMCap.CPU = 1 // ceiling 0.85: the 1-core guess is granted 0.85
		return s, nil
	})
	guess := &config.Job{Name: "lint"}
	slot, err := m.Enter(context.Background(), guess, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	a, _ := m.Admission("lint")
	if !a.Guessed || a.Limited || a.Grant.CPU >= a.Ask.CPU {
		t.Fatalf("fixture: %+v", a)
	}
	if a.Reduced() {
		t.Errorf("%+v: an uncapped container is not reduced", a)
	}
	slot.Done(JobEnd{Exit: intp(1)}) // its own failure
	if got := m.Finish(RunEnd{OK: false, Total: 1}); got != sched.OutcomeGate {
		t.Errorf("run outcome %q, want gate", got)
	}
}

// Design §4.8.6: a reduced-grant attempt killed for memory is retried; when the retry passes, the job is no reduced
// failure. Another job's plain failure then leaves the run a gate failure, not load-affected.
func TestRecoveredReducedAttemptIsNotAReducedFailure(t *testing.T) {
	m := enforcing(t, hostLoad(3.2)) // ceiling 10.2 cores: e2e asks 9 and gets 7.0
	for _, end := range []JobEnd{{OK: false, Resource: true}, {OK: true}} {
		slot, err := m.Enter(context.Background(), e2e, false, nil)
		if err != nil || slot == nil {
			t.Fatal(slot, err)
		}
		if a, _ := m.Admission("e2e"); !a.Reduced() {
			t.Fatalf("fixture: %+v is not reduced", a)
		}
		slot.Done(end)
	}
	unit := &config.Job{Name: "unit", Weight: &config.Weight{CPU: 1, Mem: gib}}
	slot, err := m.Enter(context.Background(), unit, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	slot.Done(JobEnd{Exit: intp(1)}) // its own failure
	if got := m.Finish(RunEnd{OK: false, Total: 2}); got != sched.OutcomeGate {
		t.Errorf("run outcome %q, want gate", got)
	}
}

// A refusal names only what admission knew: with no floor (a critical memory pressure refused the job before one was
// worked out) it gives the ask alone, and a shortfall of memory is named as memory, not as the CPU floor.
func TestBusyMessageNamesWhatItKnows(t *testing.T) {
	noFloor := (&BusyError{Waited: time.Minute, Ask: sched.Pool{CPU: 9, Mem: 4 * gib}}).Error()
	if strings.Contains(noFloor, "at least") || !strings.Contains(noFloor, "this job asks 9.0 cores") {
		t.Errorf("%q", noFloor)
	}
	m := enforcing(t, func(context.Context) (sched.Sample, error) {
		s := idle()
		s.VM.Mem = 14 * gib // other containers leave less than 8 GiB under the VM's 14.45 GiB ceiling
		return s, nil
	})
	m.Queue = 100 * time.Millisecond
	big := &config.Job{Name: "big", Weight: &config.Weight{CPU: 1, Mem: 8 * gib}}
	_, err := m.Enter(context.Background(), big, false, nil)
	var busy *BusyError
	if !errors.As(err, &busy) || !busy.OtherBelowFloor {
		t.Fatalf("fixture: %v", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "less than that") || !strings.Contains(msg, "other load alone leaves less than its 8.0 GiB of memory") {
		t.Errorf("%q", msg)
	}
}
