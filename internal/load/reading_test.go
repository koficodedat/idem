package load

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

// Design §4.8.3: the monitor's poller keeps its reading for the run's waiters, so a job admitted right after a poll
// decides on that reading and takes no machine sample of its own (about 3.5 s on a Mac).
func TestAJobAdmittedAfterAPollTakesNoSampleOfItsOwn(t *testing.T) {
	var own atomic.Int32
	m := newMon(t, func(context.Context) (sched.Sample, error) { return idle(), nil }, nil)
	m.Mode, m.Now = userconfig.Enforce, nil
	m.Store.Readings = &sched.Readings{}
	m.Store.Sample = func(context.Context) (sched.Sample, error) { own.Add(1); return idle(), nil }
	m.Store.Spacing, m.Store.PollMin, m.Store.PollMax = time.Nanosecond, 5*time.Millisecond, 10*time.Millisecond
	m.pollCtx = context.Background()
	m.pollOnce()
	slot, err := m.Enter(context.Background(), &config.Job{Name: "unit", Weight: &config.Weight{Mem: gib}}, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	slot.Done(JobEnd{OK: true})
	if n := own.Load(); n != 0 {
		t.Errorf("the waiter took %d samples of its own after the monitor's poll", n)
	}
}
