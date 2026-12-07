package runner

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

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

// Design §4.8.5: limits.run is wall time from the start of the run, in every mode. The clock knows nothing of jobs:
// it ends the run at its limit whether a job works, waits or nothing runs at all.
func TestRunClockEndsTheRunAtItsLimit(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	c := startRunClock(30*time.Millisecond, cancel)
	defer c.stop()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the deadline never fell")
	}
	var rd runDeadline
	if !errors.Is(context.Cause(ctx), ErrRunDeadline) || !errors.As(context.Cause(ctx), &rd) || rd.limit != 30*time.Millisecond {
		t.Errorf("cause %v", context.Cause(ctx))
	}
}

// A clock stopped by Close never ends the run, also when its timer fired just before and waits for the lock.
func TestStoppedClockNeverEndsTheRun(t *testing.T) {
	var rec cancelRecorder
	c := startRunClock(time.Hour, rec.cancel)
	c.stop()
	c.fire() // the timer's firing that lost the race to stop
	c.stop() // twice is fine
	if rec.count() != 0 {
		t.Errorf("a stopped clock ended the run: %v", rec.cause)
	}
}

// A negative limit is no clock: a post-deploy target has its own (design §4.9).
func TestNilClockIsANoOp(t *testing.T) {
	var rec cancelRecorder
	c := startRunClock(-1, rec.cancel)
	if c != nil {
		t.Fatalf("a negative limit is no clock: %+v", c)
	}
	c.fire()
	c.stop()
	if rec.count() != 0 {
		t.Errorf("a nil clock cancelled the run")
	}
}
