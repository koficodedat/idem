package sched

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// asleep is at with its wall clock moved by d (whole seconds) and its monotonic reading kept: the clocks as a Mac reads
// them after sleeping for d, since Go's monotonic clock on darwin does not advance while the machine sleeps. A negative
// d is a wall clock stepped back. It reaches into time.Time's layout, and checks that it did what it says.
func asleep(t *testing.T, at time.Time, d time.Duration) time.Time {
	t.Helper()
	const hasMonotonic = uint64(1) << 63
	const nsecBits = 30
	orig := at
	p := (*struct {
		wall uint64
		ext  int64
		loc  *time.Location
	})(unsafe.Pointer(&at))
	if p.wall&hasMonotonic == 0 || d%time.Second != 0 {
		t.Fatalf("asleep needs a time with a monotonic reading and whole seconds (%v, %s)", orig, d)
	}
	secs := int64(p.wall<<1>>(nsecBits+1)) + int64(d/time.Second)
	p.wall = hasMonotonic | uint64(secs)<<nsecBits | p.wall&(1<<nsecBits-1)
	if at.Sub(orig) != 0 || at.Round(0).Sub(orig.Round(0)) != d {
		t.Fatalf("asleep: monotonic moved %s, wall %s; want 0 and %s", at.Sub(orig), at.Round(0).Sub(orig.Round(0)), d)
	}
	return at
}

// Design §4.8.3: a reading is fresh only on both clocks. A reading taken just before a Mac slept reads as a moment old
// on the monotonic clock after it wakes, while the machine may have changed for hours: it is not reused.
func TestAReadingFromBeforeASleepIsNotReused(t *testing.T) {
	s := fastStore(t.TempDir())
	var n atomic.Int32
	s.Sample = countingSample(&n, marked(1))
	s.Readings = &Readings{}
	s.Readings.put(Reading{Sample: marked(7), At: time.Now()})
	s.clock = func() time.Time { return asleep(t, time.Now(), 8*time.Hour) }
	tk, err := s.Ticket(context.Background(), holder("r1", "alpha", "unit"))
	if err != nil {
		t.Fatal(err)
	}
	var saw Sample
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{Mem: gib}, func(sm Sample, _ []Lease) Decision { saw = sm; return Decision{OK: true} }, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if n.Load() != 1 || saw.Load1 != 1 {
		t.Errorf("took %d samples and decided on load %.0f after an 8 h sleep, want a sample of its own (load 1)", n.Load(), saw.Load1)
	}
}

// A wall clock stepped back makes no reading stale: its wall age is negative, and the monotonic age decides.
func TestAReadingIsFreshAfterTheWallClockStepsBack(t *testing.T) {
	s := fastStore(t.TempDir())
	var n atomic.Int32
	s.Sample = countingSample(&n, marked(1))
	s.Readings = &Readings{}
	s.Readings.put(Reading{Sample: marked(7), At: time.Now()})
	s.clock = func() time.Time { return asleep(t, time.Now(), -time.Hour) }
	tk, err := s.Ticket(context.Background(), holder("r1", "alpha", "unit"))
	if err != nil {
		t.Fatal(err)
	}
	var saw Sample
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{Mem: gib}, func(sm Sample, _ []Lease) Decision { saw = sm; return Decision{OK: true} }, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if n.Load() != 0 || saw.Load1 != 7 {
		t.Errorf("took %d samples and decided on load %.0f, want the kept reading (load 7)", n.Load(), saw.Load1)
	}
}

// The decision itself checks the reading's age, under the admit lock: a reading a waiter carried across a wait (in
// its lane's queue, behind an oversized head) that is now older than sampleFresh, on either clock, is not decided on;
// the pass asks for a new one.
func TestADecisionNeverReadsAReadingOlderThanTheBound(t *testing.T) {
	for _, c := range []struct {
		name  string
		clock func() time.Time
	}{
		{"6 s later", func() time.Time { return time.Now().Add(6 * time.Second) }},
		{"after an 8 h sleep", func() time.Time { return asleep(t, time.Now(), 8*time.Hour) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := fastStore(t.TempDir())
			pre := &Reading{Sample: marked(7), At: time.Now()}
			s.clock = c.clock
			tk, err := s.Ticket(context.Background(), holder("r1", "alpha", "unit"))
			if err != nil {
				t.Fatal(err)
			}
			defer tk.Cancel()
			h, w, err := s.tryWith(context.Background(), tk, InVM, Pool{Mem: gib}, func(Sample, []Lease) Decision { return Decision{OK: true} }, pre)
			if err != nil {
				t.Fatal(err)
			}
			if h != nil {
				h.Release()
				t.Fatal("admitted on a reading older than the bound")
			}
			if !w.sample {
				t.Errorf("waits %q (%s), want a new reading", w.key, w.why)
			}
		})
	}
}
