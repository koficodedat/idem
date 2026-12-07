package sched

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// Since 0.4 a wait for admission counts against limits.run in every mode (design §4.8.5), so admission must cost the
// spacing and little else. Four jobs that all fit enter at once on an idle machine, with the default poll interval
// (1 s, doubling to 5 s) and a short spacing: each is admitted at least a spacing after the one before, and no waiter
// ever waits longer than a spacing between passes (it waits what is left of the spacing, or a short queued poll), never
// the doubling poll. Before, a job waiting only for the spacing polled at 1 s, 2 s, 4 s, and a queued one learned it
// was the head only at its next poll. What is checked are the leases' admission times and the waits the waiters
// chose, not how long the test took, so a busy machine cannot fail it. The admit lock's own 50 ms retry is
// lock.AcquireEvery's (TestAcquireEveryRetriesAtItsInterval).
func TestAdmissionsComeASpacingApart(t *testing.T) {
	const spacing = 100 * time.Millisecond
	var mu sync.Mutex
	var waits []time.Duration
	s := Store{Dir: t.TempDir(), Spacing: spacing, Heartbeat: 20 * time.Millisecond,
		Sample: func(context.Context) (Sample, error) { return Sample{}, nil },
		slept:  func(d time.Duration) { mu.Lock(); waits = append(waits, d); mu.Unlock() }}
	var at []time.Time
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tk, err := s.Ticket(context.Background(), holder(fmt.Sprintf("r%d", i), "alpha", "unit"))
			if err != nil {
				t.Error(err)
				return
			}
			h, err := s.Admit(context.Background(), tk, Pool{Mem: gib}, atMost(10), nil)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			at = append(at, h.Lease().Admitted)
			mu.Unlock()
			t.Cleanup(h.Release)
		}()
	}
	wg.Wait()
	slices.SortFunc(at, func(a, b time.Time) int { return a.Compare(b) })
	if len(at) != 4 {
		t.Fatalf("admitted %d of 4", len(at))
	}
	// The spacing itself holds (design §4.8.3), by the leases' own admission times...
	for i := 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap < spacing-10*time.Millisecond {
			t.Errorf("admissions %d and %d came %s apart, under the %s spacing: %v", i-1, i, gap, spacing, at)
		}
	}
	// ...and no waiter waited longer than what is left of a spacing (plus the 5 ms margin for the file times' grain).
	mu.Lock()
	defer mu.Unlock()
	if len(waits) == 0 {
		t.Fatal("no waiter waited: the four jobs were never spaced")
	}
	for _, d := range waits {
		if d > spacing+5*time.Millisecond {
			t.Errorf("a waiter waited %s between passes, more than the %s spacing: %v", d, spacing, waits)
			break
		}
	}
}

// A waiter samples the machine without holding the admit lock: a slow sample (Docker taking seconds to answer) must
// not hold up every other waiter's pass, nor a ticket being taken.
func TestSampleIsTakenWithoutTheAdmitLock(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) {
		once.Do(func() { close(entered) })
		<-release
		return Sample{}, nil
	}
	tk, err := s.Ticket(context.Background(), holder("r1", "alpha", "unit"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		h, err := s.Admit(context.Background(), tk, Pool{Mem: gib}, atMost(10), nil)
		if h != nil {
			h.Release()
		}
		done <- err
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	rel, err := s.lock(ctx, holder("r2", "beta", "unit"), nil)
	cancel()
	if err == nil {
		rel()
	}
	close(release)
	if aerr := <-done; aerr != nil {
		t.Errorf("admit: %v", aerr)
	}
	if err != nil {
		t.Fatalf("the admit lock was held while a waiter sampled the machine: %v", err)
	}
}

// The sample a decision reads is never older than sampleFresh, and each decision takes its own: a waiter for memory
// sees the machine as it is now (design §4.8.3).
func TestEachDecisionReadsAFreshSample(t *testing.T) {
	s := fastStore(t.TempDir())
	var mu sync.Mutex
	samples := 0
	s.Sample = func(context.Context) (Sample, error) {
		mu.Lock()
		defer mu.Unlock()
		samples++
		return Sample{}, nil
	}
	decisions := 0
	decide := func(Sample, []Lease) Decision {
		decisions++
		if decisions < 3 {
			return Decision{Kind: KindMem, Why: "no room yet"}
		}
		return Decision{OK: true}
	}
	tk, err := s.Ticket(context.Background(), holder("r1", "alpha", "unit"))
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.Admit(context.Background(), tk, Pool{Mem: gib}, decide, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	mu.Lock()
	defer mu.Unlock()
	if decisions != 3 || samples != 3 {
		t.Errorf("%d decisions read %d samples, want one each", decisions, samples)
	}
}
