package runner

import (
	"context"
	"sync"
	"time"
)

// runClock is limits.run (design §4.8.5): wall time from the start of the run, in every mode. The session starts it
// when it opens, after the image pull, and it ends the run through cancel at its limit, whatever the run's jobs are
// doing then: waits for memory, for the heavy lane and for exclusive locks count. Since 0.4 it never pauses (before,
// enforce counted only the time in which a job worked). What the deadline means is the caller's to say: a run in
// which every job had passed when it fell still passes (Session.RunJobs), and with the scheduler on a job it stopped
// is not tested.
type runClock struct {
	mu      sync.Mutex
	limit   time.Duration
	timer   *time.Timer
	stopped bool // by Close, or by the deadline itself
	cancel  context.CancelCauseFunc
}

// startRunClock starts a clock that ends the run through cancel once limit has passed. A negative limit means no
// clock: nil, whose methods do nothing (a post-deploy target has its own, design §4.9).
func startRunClock(limit time.Duration, cancel context.CancelCauseFunc) *runClock {
	if limit < 0 {
		return nil
	}
	c := &runClock{limit: limit, cancel: cancel}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timer = time.AfterFunc(limit, c.fire)
	return c
}

// fire ends the run, unless the clock was stopped first: a timer that fires just as Close stops it, and waits for
// the lock, must not end a run that is over.
func (c *runClock) fire() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	c.stopped = true
	c.cancel(runDeadline{c.limit})
}

// stop stops the clock for good: the session is closing. It is safe to call twice.
func (c *runClock) stop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	if c.timer != nil {
		c.timer.Stop()
	}
}
