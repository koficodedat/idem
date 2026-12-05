package runner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeNow is a clock a test moves by hand.
type fakeNow struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeNow) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeNow) at(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = time.Unix(0, 0).Add(d)
}

func newFake() *fakeNow { f := &fakeNow{}; f.at(0); return f }

// cancelRecorder counts the run's cancels and keeps the last cause.
type cancelRecorder struct {
	mu    sync.Mutex
	n     int
	cause error
}

func (r *cancelRecorder) cancel(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	r.cause = err
}

func (r *cancelRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// left is the working time that remains. Once the clock has expired (the limit is used up, or it was stopped) nothing
// remains: zero.
func left(c *workClock) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expired {
		return 0
	}
	used := c.used
	if c.working > 0 {
		used += c.now().Sub(c.since)
	}
	return c.limit - used
}

func TestWorkClockRunsOnlyWhileWorking(t *testing.T) {
	f := newFake()
	var rec cancelRecorder
	limit := time.Hour // the real timer never fires here; the fake time decides what is used
	c := newWorkClock(limit, f.now, rec.cancel)
	end := c.Begin()
	f.at(2 * time.Second)
	end()
	f.at(10 * time.Second) // eight seconds with nothing working: not counted
	if got := left(c); got != limit-2*time.Second {
		t.Errorf("left after a pause = %s, want %s", got, limit-2*time.Second)
	}
	end2 := c.Begin()
	defer end2()
	f.at(11 * time.Second)
	if got := left(c); got != limit-3*time.Second {
		t.Errorf("left = %s, want %s", got, limit-3*time.Second)
	}
	if rec.count() != 0 {
		t.Errorf("cancelled %d times", rec.count())
	}
}

func TestOverlappingWorkCountsOnce(t *testing.T) {
	f := newFake()
	var rec cancelRecorder
	limit := time.Hour
	c := newWorkClock(limit, f.now, rec.cancel)
	endA := c.Begin()
	f.at(1 * time.Second)
	endB := c.Begin()
	f.at(3 * time.Second)
	endA()
	endA() // a second end counts once
	f.at(5 * time.Second)
	if got := left(c); got != limit-5*time.Second {
		t.Errorf("b still works: left = %s, want %s", got, limit-5*time.Second)
	}
	endB()
	f.at(9 * time.Second)
	if got := left(c); got != limit-5*time.Second {
		t.Errorf("two jobs working for 0-3 s and 1-5 s use 5 s, not 7: left = %s", got)
	}
}

// Review focus 3: the timer fires just as the last working job ends while another job of the run is queued. The
// firing that lost the race must not end the run.
func TestStaleFireDoesNothing(t *testing.T) {
	f := newFake()
	var rec cancelRecorder
	c := newWorkClock(time.Hour, f.now, rec.cancel)
	end := c.Begin()
	c.mu.Lock()
	stale := c.gen // the generation the armed timer will fire with
	c.mu.Unlock()
	f.at(time.Hour) // the whole limit used...
	end()           // ...and the last working job ends just before its timer gets the lock
	c.fire(stale)
	if rec.count() != 0 {
		t.Fatalf("a stale firing ended the run with nothing working: %v", rec.cause)
	}
	// The time is still used up: the next job to start working is stopped at once.
	end2 := c.Begin()
	defer end2()
	deadline := time.Now().Add(2 * time.Second)
	for rec.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if rec.count() != 1 || !errors.Is(rec.cause, ErrRunDeadline) {
		t.Errorf("cancels %d, cause %v", rec.count(), rec.cause)
	}

	// The queued job starts working before the stale firing gets the lock: it must not end the run early either.
	var rec2 cancelRecorder
	f2 := newFake()
	c2 := newWorkClock(time.Hour, f2.now, rec2.cancel)
	endA := c2.Begin()
	c2.mu.Lock()
	stale = c2.gen
	c2.mu.Unlock()
	f2.at(10 * time.Minute)
	endA()
	endB := c2.Begin()
	defer endB()
	c2.fire(stale)
	if rec2.count() != 0 {
		t.Errorf("a stale firing ended the run with 50 minutes left: %v", rec2.cause)
	}
}

func TestWorkClockEndsTheRunWhileWorking(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	c := newWorkClock(30*time.Millisecond, time.Now, cancel)
	end := c.Begin()
	defer end()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the deadline never fell while a job worked")
	}
	if !errors.Is(context.Cause(ctx), ErrRunDeadline) {
		t.Errorf("cause %v", context.Cause(ctx))
	}
}

func TestNilClockIsANoOp(t *testing.T) {
	var rec cancelRecorder
	c := newWorkClock(-1, time.Now, rec.cancel)
	if c != nil {
		t.Fatalf("a negative limit is no clock: %+v", c)
	}
	end := c.Begin()
	end()
	end()
	c.stop()
	if rec.count() != 0 {
		t.Errorf("a nil clock cancelled the run")
	}
}

// A job that starts working after the time is used up ends the run before Begin returns, so the job can see the
// run is over before its first step (design §4.8.5: it is not started).
func TestBeginAfterTheTimeIsUsedUpEndsTheRunAtOnce(t *testing.T) {
	f := newFake()
	var rec cancelRecorder
	c := newWorkClock(time.Hour, f.now, rec.cancel)
	end := c.Begin()
	f.at(time.Hour)
	end()
	end2 := c.Begin()
	defer end2()
	if rec.count() != 1 || !errors.Is(rec.cause, ErrRunDeadline) {
		t.Errorf("cancels %d, cause %v: want the run ended before Begin returned", rec.count(), rec.cause)
	}
	end3 := c.Begin()
	defer end3()
	time.Sleep(20 * time.Millisecond)
	if rec.count() != 1 {
		t.Errorf("ended %d times", rec.count())
	}
}

// slowCancel is a run cancel that takes a while, so a Begin racing it can be caught returning before the run ended.
type slowCancel struct {
	entered chan struct{}
	done    atomic.Bool
}

func (s *slowCancel) cancel(error) {
	close(s.entered)
	time.Sleep(100 * time.Millisecond)
	s.done.Store(true)
}

// A Begin that finds the time used up returns only once the run has ended, also when another Begin or the timer
// ended it a moment before: the job must see the run is over before its first step.
func TestBeginReturnsOnlyOnceTheRunEnded(t *testing.T) {
	t.Run("used up", func(t *testing.T) {
		f := newFake()
		sc := &slowCancel{entered: make(chan struct{})}
		c := newWorkClock(time.Hour, f.now, sc.cancel)
		end := c.Begin()
		f.at(time.Hour)
		end()
		go c.Begin() // finds the time used up and ends the run
		<-sc.entered
		c.Begin()
		if !sc.done.Load() {
			t.Error("Begin returned before the run ended")
		}
	})
	t.Run("timer", func(t *testing.T) {
		sc := &slowCancel{entered: make(chan struct{})}
		c := newWorkClock(time.Hour, newFake().now, sc.cancel)
		c.Begin()
		c.mu.Lock()
		gen := c.gen
		c.mu.Unlock()
		go c.fire(gen) // the timer fires
		<-sc.entered
		c.Begin()
		if !sc.done.Load() {
			t.Error("Begin returned before the run ended")
		}
	})
}
