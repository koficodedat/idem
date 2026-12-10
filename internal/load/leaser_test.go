package load

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

// fakeLeaser is the hub's lease for the jobs of a host command.
type fakeLeaser struct {
	mu       sync.Mutex
	asked    []string
	lanes    []sched.Lane
	mems     []int64
	released int
	err      error
	skip     bool // the hub cannot be used: nil release, nil error
}

func (l *fakeLeaser) Lease(ctx context.Context, job string, lane sched.Lane, mem int64, wait func(string)) (func(), error) {
	l.mu.Lock()
	l.asked = append(l.asked, job)
	l.lanes = append(l.lanes, lane)
	l.mems = append(l.mems, mem)
	l.mu.Unlock()
	if l.err != nil {
		return nil, l.err
	}
	if l.skip {
		return nil, nil
	}
	if wait != nil {
		wait("the hub's turn")
	}
	return func() { l.mu.Lock(); l.released++; l.mu.Unlock() }, nil
}

func (l *fakeLeaser) state() (asked []string, released int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.asked...), l.released
}

// A job asks the hub for a lease, whatever its lane and even in observe mode, and keeps it until it is done.
func TestJobHoldsTheHubLeaseUntilDone(t *testing.T) {
	l := &fakeLeaser{}
	m := quick(t, newMon(t, oneAtATime, nil))
	m.Leaser = l
	var told []string
	light, err := m.Enter(context.Background(), job("unit"), true, func(s string) { told = append(told, s) })
	if err != nil || light == nil {
		t.Fatal(light, err)
	}
	heavy, err := m.Enter(context.Background(), heavyOne("e2e"), true, nil)
	if err != nil || heavy == nil {
		t.Fatal(heavy, err)
	}
	asked, released := l.state()
	if len(asked) != 2 || asked[0] != "unit" || asked[1] != "e2e" || released != 0 {
		t.Fatalf("while the jobs run: asked %v, released %d", asked, released)
	}
	if l.lanes[0] != sched.Light || l.lanes[1] != sched.Heavy {
		t.Errorf("lanes %v", l.lanes)
	}
	if len(told) != 1 {
		t.Errorf("the wait callback was passed on %d times, want 1: %v", len(told), told)
	}
	light.Done(JobEnd{OK: true})
	heavy.Done(JobEnd{OK: true})
	heavy.Done(JobEnd{OK: true}) // a second Done must not give the lease back twice
	if _, released := l.state(); released != 2 {
		t.Errorf("released %d times, want 2", released)
	}
	// The scheduler's own files still count the job: the hub orders, the files account.
	if n := len(m.Store.Leases()); n != 0 {
		t.Errorf("%d store leases after Done", n)
	}
}

func TestJobStillTakesItsStoreLeaseWhileItHoldsTheHubLease(t *testing.T) {
	l := &fakeLeaser{}
	m := quick(t, newMon(t, oneAtATime, nil))
	m.Leaser = l
	s, err := m.Enter(context.Background(), heavyOne("e2e"), true, nil)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	defer s.Done(JobEnd{OK: true})
	if ls := m.Store.Leases(); len(ls) != 1 || ls[0].Job != "e2e" || ls[0].Lane != sched.Heavy {
		t.Errorf("store leases %+v: old idem binaries must still see this job", ls)
	}
}

// A hub that cannot be used leaves the job as it was: no lease, no error.
func TestJobWithAnUnusableHubIsUnchanged(t *testing.T) {
	l := &fakeLeaser{skip: true}
	m := quick(t, newMon(t, oneAtATime, nil))
	m.Leaser = l
	s, err := m.Enter(context.Background(), heavyOne("e2e"), true, nil)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	s.Done(JobEnd{OK: true})
	if asked, released := l.state(); len(asked) != 1 || released != 0 {
		t.Errorf("asked %v, released %d", asked, released)
	}
}

// A wait the person cancelled ends Enter with that error, and no lease is left behind.
func TestCancelledHubWaitEndsEnter(t *testing.T) {
	l := &fakeLeaser{err: context.Canceled}
	m := quick(t, newMon(t, oneAtATime, nil))
	m.Leaser = l
	s, err := m.Enter(context.Background(), heavyOne("e2e"), true, nil)
	if !errors.Is(err, context.Canceled) || s != nil {
		t.Fatalf("slot %v, err %v", s, err)
	}
	if n := len(m.Store.Leases()); n != 0 {
		t.Errorf("%d store leases left", n)
	}
}

// busyHub is a hub whose heavy lane someone else holds: Lease waits until its ctx ends, as lease.Gate does.
type busyHub struct{}

func (busyHub) Lease(ctx context.Context, _ string, _ sched.Lane, _ int64, _ func(string)) (func(), error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// In enforce the hub wait is bounded by the same queue limit as the store's, and ends as the store's does: a BusyError
// (exit 3), never a hang.
func TestHubWaitIsBoundedByTheQueueLimitInEnforce(t *testing.T) {
	m := quick(t, newMon(t, oneAtATime, nil))
	m.Mode, m.Queue, m.Leaser = userconfig.Enforce, 200*time.Millisecond, busyHub{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	s, err := m.Enter(ctx, heavyOne("e2e"), true, nil)
	var busy *BusyError
	if !errors.As(err, &busy) || s != nil {
		t.Fatalf("slot %v, err %v: want a BusyError", s, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("the 200ms queue limit ended the hub wait after %v", d)
	}
	if n := len(m.Store.Leases()); n != 0 {
		t.Errorf("%d store leases left", n)
	}
}

// In observe the hub wait is bounded too (limits.queue, else 15 min), and then the job goes on with the files alone.
func TestHubWaitIsBoundedInObserveAndFallsBackToTheFiles(t *testing.T) {
	m := quick(t, newMon(t, oneAtATime, nil))
	m.Queue, m.Leaser = 200*time.Millisecond, busyHub{}
	start := time.Now()
	s, err := m.Enter(context.Background(), heavyOne("e2e"), true, nil)
	if err != nil || s == nil {
		t.Fatalf("slot %v, err %v: observe goes on without the hub", s, err)
	}
	defer s.Done(JobEnd{OK: true})
	if d := time.Since(start); d > time.Second {
		t.Errorf("the hub wait took %v", d)
	}
	if ls := m.Store.Leases(); len(ls) != 1 {
		t.Errorf("store leases %+v: the job must still be counted", ls)
	}
}

// A hub run has no push to hold up: no limit.
func TestHubWaitHasNoLimitWithNoQueueLimit(t *testing.T) {
	m := quick(t, newMon(t, oneAtATime, nil))
	m.Mode, m.Queue, m.NoQueueLimit, m.Leaser = userconfig.Enforce, 50*time.Millisecond, true, busyHub{}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_, err := m.Enter(ctx, heavyOne("e2e"), true, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err %v: only the caller's ctx may end the wait", err)
	}
}

// With the mode off the monitor does nothing, and the hub is not asked.
func TestOffMonitorDoesNotAskTheHub(t *testing.T) {
	l := &fakeLeaser{}
	m := newMon(t, oneAtATime, nil)
	m.Mode = userconfig.Off
	m.Leaser = l
	if s, err := m.Enter(context.Background(), heavyOne("e2e"), true, nil); s != nil || err != nil {
		t.Fatal(s, err)
	}
	if asked, _ := l.state(); len(asked) != 0 {
		t.Errorf("asked %v", asked)
	}
}
