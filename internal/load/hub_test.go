package load

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

// room for exactly one default-sized job (1 GiB) at a time.
func oneAtATime(context.Context) (sched.Sample, error) {
	s := idle()
	s.HostCap = sched.Pool{CPU: 12, Mem: gib*100/85 + 1<<20}
	s.Host = sched.Pool{}
	return s, nil
}

// quick makes admission poll fast so the tests do not wait on its defaults.
func quick(t *testing.T, m *Monitor) *Monitor {
	t.Helper()
	m.Now = nil // real time: leases are stamped with it
	m.Store.Sample, m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = oneAtATime, time.Nanosecond, 5*time.Millisecond, 10*time.Millisecond
	return m
}

// second tries a second job's Enter from another monitor on the same store, as another run of the hub would.
func second(m *Monitor, wait func(string)) chan error {
	done := make(chan error, 1)
	go func() {
		m2 := &Monitor{Mode: m.Mode, Store: m.Store, MetricsDir: m.MetricsDir, Repo: "other", RunID: "R2", Take: oneAtATime,
			Queue: m.Queue, AdmitAlways: m.AdmitAlways, NoQueueLimit: m.NoQueueLimit}
		s, err := m2.Enter(context.Background(), job("b"), true, wait)
		if s != nil {
			s.Done(JobEnd{OK: true})
		}
		done <- err
	}()
	return done
}

// The hub queues even when the user config says observe, and container limits still follow the user's setting.
func TestAdmitAlwaysQueuesInObserveAndSetsNoLimits(t *testing.T) {
	m := quick(t, newMon(t, oneAtATime, nil))
	m.AdmitAlways = true
	first, err := m.Enter(context.Background(), job("a"), false, nil)
	if err != nil || first == nil {
		t.Fatal(first, err)
	}
	var why string
	done := second(m, func(w string) { why = w })
	select {
	case err := <-done:
		t.Fatalf("admitted while the only slot was held: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if cpus, shares, mem := m.Limits("a"); cpus != 0 || shares != 0 || mem != 0 {
		t.Errorf("the hub in observe limited a container: %v %d %d", cpus, shares, mem)
	}
	if n := m.IdemCPUs("a"); n != 0 {
		t.Errorf("the hub in observe set IDEM_CPUS: %d", n)
	}
	if a, ok := m.Admission("a"); !ok || a.Quota != 0 || a.IdemCPUs != 0 {
		t.Errorf("admission %+v", a)
	}
	first.Done(JobEnd{OK: true})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if why == "" {
		t.Error("the waiting job was never told why it waited")
	}
}

// Sync behavior: without the option, observe admits at once, as it always did.
func TestObserveWithoutAdmitAlwaysStillNeverWaits(t *testing.T) {
	m := quick(t, newMon(t, oneAtATime, nil))
	first, err := m.Enter(context.Background(), job("a"), false, nil)
	if err != nil || first == nil {
		t.Fatal(first, err)
	}
	defer first.Done(JobEnd{OK: true})
	select {
	case err := <-second(m, func(w string) { t.Errorf("observe waited: %s", w) }):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("observe made a job wait")
	}
}

// Off means no scheduler at all: the hub option does not turn it on.
func TestAdmitAlwaysDoesNotTurnOffOn(t *testing.T) {
	m := newMon(t, oneAtATime, nil)
	m.Mode, m.AdmitAlways = userconfig.Off, true
	s, err := m.Enter(context.Background(), job("a"), false, nil)
	if s != nil || err != nil || m.Enabled() {
		t.Errorf("off: slot %v err %v enabled %v", s, err, m.Enabled())
	}
}

// With no queue limit a job waits past limits.queue instead of being refused; with it, it is refused.
func TestNoQueueLimitWaitsPastTheQueue(t *testing.T) {
	for _, noLimit := range []bool{false, true} {
		m := quick(t, newMon(t, oneAtATime, nil))
		m.Mode, m.Queue, m.NoQueueLimit = userconfig.Enforce, 100*time.Millisecond, noLimit
		first, err := m.Enter(context.Background(), job("a"), true, nil)
		if err != nil {
			t.Fatal(err)
		}
		done := second(m, nil)
		time.Sleep(400 * time.Millisecond) // four times the queue limit
		if !noLimit {
			err := <-done
			var busy *BusyError
			if !errors.As(err, &busy) {
				t.Errorf("with a queue limit the second job must be refused, got %v", err)
			}
			first.Done(JobEnd{OK: true})
			continue
		}
		select {
		case err := <-done:
			t.Fatalf("no queue limit: the job gave up after the limit: %v", err)
		default:
		}
		first.Done(JobEnd{OK: true})
		if err := <-done; err != nil {
			t.Errorf("no queue limit: %v", err)
		}
	}
}

// A cancelled run still ends a wait that has no limit, and it is not a busy machine.
func TestNoQueueLimitWaitEndsWithTheRun(t *testing.T) {
	m := quick(t, newMon(t, oneAtATime, nil))
	m.AdmitAlways, m.NoQueueLimit = true, true
	first, err := m.Enter(context.Background(), job("a"), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Done(JobEnd{OK: true})
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() {
		_, err := m.Enter(ctx, job("b"), true, nil)
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-got:
		if err == nil || IsRefusal(err) {
			t.Errorf("a cancelled wait must return the cancellation, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end when the run was cancelled")
	}
}

// An exclusive lock wait has no bound either, in observe unclocked (the hub's run has no run clock) or in enforce.
func TestNoQueueLimitLeavesLockWaitsUnbounded(t *testing.T) {
	for _, mode := range []userconfig.Mode{userconfig.Observe, userconfig.Enforce} {
		m := newMon(t, nil, nil)
		m.Mode, m.Queue, m.NoQueueLimit = mode, 20*time.Millisecond, true
		ctx, cancel := m.BoundLockWait(context.Background(), true)
		time.Sleep(60 * time.Millisecond)
		if ctx.Err() != nil {
			t.Errorf("%s: the lock wait was bounded", mode)
		}
		if err := m.LockWaitErr(context.Background(), ctx, nil, time.Now(), "", true); err != nil {
			t.Errorf("%s: %v", mode, err)
		}
		cancel()
	}
}
