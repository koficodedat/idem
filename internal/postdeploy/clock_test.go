package postdeploy

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeNow struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeNow) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeNow) add(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

func TestClockStartsWithTheFirstContext(t *testing.T) {
	n := &fakeNow{t: time.Unix(0, 0)}
	c := NewClock(time.Hour, n.now)
	n.add(10 * time.Minute)
	if got := c.left(); got != time.Hour {
		t.Fatalf("before Context: left %s, want 1h0m0s", got)
	}
	_, cancel := c.Context(context.Background())
	defer cancel()
	n.add(10 * time.Minute)
	if got := c.left(); got != 50*time.Minute {
		t.Fatalf("left %s, want 50m0s", got)
	}
}

func TestClockCountsNestedPauses(t *testing.T) {
	n := &fakeNow{t: time.Unix(0, 0)}
	c := NewClock(time.Hour, n.now)
	_, cancel := c.Context(context.Background())
	defer cancel()
	n.add(10 * time.Minute) // runs: 50m left

	r1 := c.Pause()
	n.add(5 * time.Minute)
	r2 := c.Pause() // a second job waits at the same time
	n.add(5 * time.Minute)
	r1() // one wait ends; the other still holds the clock
	n.add(5 * time.Minute)
	if got := c.left(); got != 50*time.Minute {
		t.Fatalf("while one pause is open: left %s, want 50m0s", got)
	}
	r2()
	r2() // a second resume of the same pause counts once
	n.add(5 * time.Minute)
	if got := c.left(); got != 45*time.Minute {
		t.Fatalf("after both resumed: left %s, want 45m0s", got)
	}
	r3 := c.Pause()
	n.add(time.Minute)
	if got := c.left(); got != 45*time.Minute {
		t.Fatalf("after a double resume, a new pause must still stop the clock: left %s", got)
	}
	r3()
}

func TestClockContextEndsWithTargetTimeout(t *testing.T) {
	c := NewClock(20*time.Millisecond, time.Now)
	ctx, cancel := c.Context(context.Background())
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the context never ended")
	}
	if cause := context.Cause(ctx); !errors.Is(cause, ErrTargetTimeout) {
		t.Fatalf("cause %v, want ErrTargetTimeout", cause)
	}
	// A context asked for after the time is used up ends at once.
	late, cancel2 := c.Context(context.Background())
	defer cancel2()
	if !errors.Is(context.Cause(late), ErrTargetTimeout) {
		t.Fatalf("late context: cause %v", context.Cause(late))
	}
}

func TestClockDoesNotRunWhilePaused(t *testing.T) {
	c := NewClock(200*time.Millisecond, time.Now)
	ctx, cancel := c.Context(context.Background())
	defer cancel()
	resume := c.Pause()
	time.Sleep(400 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("the clock ran out while paused")
	}
	resume()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the context never ended after resume")
	}
	if !errors.Is(context.Cause(ctx), ErrTargetTimeout) {
		t.Fatalf("cause %v", context.Cause(ctx))
	}
}

func TestClockCancelIsNotATimeout(t *testing.T) {
	c := NewClock(time.Hour, time.Now)
	ctx, cancel := c.Context(context.Background())
	cancel()
	if errors.Is(context.Cause(ctx), ErrTargetTimeout) {
		t.Fatal("a cancel must not read as a timeout")
	}
}

func TestClockPausesConcurrently(t *testing.T) {
	c := NewClock(time.Hour, time.Now)
	_, cancel := c.Context(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resume := c.Pause()
			resume()
		}()
	}
	wg.Wait()
	before := c.left()
	time.Sleep(5 * time.Millisecond)
	if c.left() >= before {
		t.Fatal("after every pause ended the clock must run again")
	}
}
