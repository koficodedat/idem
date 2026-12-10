package load

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/sample"
	"github.com/koficodedat/idem/internal/sched"
)

// countingShared is a Shared whose machine reads are counted.
func countingShared(every time.Duration) (*Shared, *atomic.Int32, *atomic.Int32) {
	var takes, stats atomic.Int32
	s := NewShared(
		func(context.Context) (sched.Sample, error) {
			takes.Add(1)
			return sched.Sample{HostCap: sched.Pool{CPU: 8, Mem: 16 * gib}, VMCap: sched.Pool{CPU: 4, Mem: 8 * gib}}, nil
		},
		func(context.Context) ([]sample.RunStat, error) { stats.Add(1); return nil, nil },
	)
	s.Every = every
	return s, &takes, &stats
}

func sharedMon(t *testing.T, s *Shared, run string) *Monitor {
	t.Helper()
	m := newMon(t, nil, nil)
	m.RunID = run
	m.Shared = s
	m.Take, m.Stats = s.Sample, s.Containers
	m.Store.Readings = s.Readings
	return m
}

func hasReading(m *Monitor) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.haveLast
}

// Six runs share one poll: the machine is read once per interval, not once per run per interval.
func TestSixRunsOnePollPerInterval(t *testing.T) {
	const every = 100 * time.Millisecond
	s, takes, stats := countingShared(every)
	var mons []*Monitor
	for _, run := range []string{"R1", "R2", "R3", "R4", "R5", "R6"} {
		m := sharedMon(t, s, run)
		mons = append(mons, m)
		m.Start()
	}
	time.Sleep(5*every + every/2)
	for _, m := range mons {
		if !hasReading(m) {
			t.Errorf("%s has no reading", m.RunID)
		}
	}
	for _, m := range mons {
		m.Stop()
	}
	// 5.5 intervals: the poll at the start and one per interval after, about 6, and never six runs' worth (36).
	if n := takes.Load(); n < 4 || n > 8 {
		t.Errorf("%d machine samples for 6 runs over 5.5 intervals, want about 6", n)
	}
	if n := stats.Load(); n < 4 || n > 8 {
		t.Errorf("%d container samples, want about 6", n)
	}
}

// With nobody attached the poll stops: a hub with no runs reads nothing.
func TestThePollStopsWithTheLastRun(t *testing.T) {
	const every = 30 * time.Millisecond
	s, takes, _ := countingShared(every)
	a, b := sharedMon(t, s, "R1"), sharedMon(t, s, "R2")
	a.Start()
	b.Start()
	time.Sleep(3 * every)
	a.Stop()
	if n := takes.Load(); n == 0 {
		t.Fatal("no samples while a run is attached")
	}
	time.Sleep(2 * every)
	n := takes.Load()
	b.Stop()
	time.Sleep(4 * every)
	if got := takes.Load(); got > n+1 {
		t.Errorf("%d samples after the last run left (it was %d), the poll did not stop", got, n)
	}
	// A run that comes later starts it again.
	c := sharedMon(t, s, "R3")
	c.Start()
	defer c.Stop()
	for i := 0; i < 100 && !hasReading(c); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !hasReading(c) {
		t.Error("a run that attached to an idle poll never got a reading")
	}
}

// A run that attaches between two polls does not wait out the interval: it gets the newest reading at once.
func TestALateRunGetsTheNewestReadingAtOnce(t *testing.T) {
	s, takes, _ := countingShared(time.Hour)
	first := sharedMon(t, s, "R1")
	first.Start()
	defer first.Stop()
	for i := 0; i < 200 && !hasReading(first); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	late := sharedMon(t, s, "R2")
	late.Start()
	defer late.Stop()
	for i := 0; i < 200 && !hasReading(late); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if !hasReading(late) {
		t.Fatal("the late run has no reading")
	}
	if n := takes.Load(); n != 1 {
		t.Errorf("%d samples: the late run caused its own", n)
	}
}

// Waiters ask for the machine through the same cache: a reading that is a moment old answers them, and many at once
// cause one read.
func TestWaitersShareOneSample(t *testing.T) {
	s, takes, _ := countingShared(time.Hour)
	s.MaxAge = time.Minute
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Sample(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := takes.Load(); n != 1 {
		t.Errorf("%d samples for 20 waiters, want 1", n)
	}
}

// An old reading is not an answer: a waiter that asks after MaxAge gets a new one.
func TestAnOldReadingIsReplaced(t *testing.T) {
	s, takes, _ := countingShared(time.Hour)
	s.MaxAge = 20 * time.Millisecond
	if _, err := s.Sample(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if _, err := s.Sample(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := takes.Load(); n != 2 {
		t.Errorf("%d samples, want 2", n)
	}
}

// A run without a Shared samples for itself, as before.
func TestARunWithoutASharedPollSamplesForItself(t *testing.T) {
	var takes atomic.Int32
	m := newMon(t, func(context.Context) (sched.Sample, error) {
		takes.Add(1)
		return sched.Sample{HostCap: sched.Pool{CPU: 8, Mem: 16 * gib}}, nil
	}, nil)
	m.Poll = 20 * time.Millisecond
	warm(t, m)
	time.Sleep(100 * time.Millisecond)
	m.Stop()
	if n := takes.Load(); n < 3 {
		t.Errorf("%d samples: the run's own poll did not run", n)
	}
}
