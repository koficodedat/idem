package runner

import (
	"context"
	"sync"
	"time"
)

// workClock is limits.run (design §4.8.5). In enforce it counts only time in which at least one job of the run is
// working, from the start of its first step to the release of its lease. Time in which every unfinished job is
// queued, for the machine or for an exclusive lock, is left out: the clock pauses and resumes, so the run deadline
// can fall only while a job is working. In off and observe the session begins it once at Open and never ends it.
type workClock struct {
	mu      sync.Mutex
	now     func() time.Time
	limit   time.Duration
	used    time.Duration // working time before since
	since   time.Time     // when working last went from 0 to 1
	working int           // jobs working now
	expired bool
	timer   *time.Timer
	gen     int // bumped whenever the timer is stopped or set, so a stale firing does nothing
	cancel  context.CancelCauseFunc
}

// newWorkClock returns a stopped clock that ends the run through cancel once limit of working time is used. now
// reads the time; time.Now outside tests. The deadline itself is a real timer, so now only decides how much time a
// pause leaves. A negative limit means no clock: nil, whose methods do nothing.
func newWorkClock(limit time.Duration, now func() time.Time, cancel context.CancelCauseFunc) *workClock {
	if limit < 0 {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	return &workClock{now: now, limit: limit, cancel: cancel}
}

// Begin marks one job as working until the returned end is called. Jobs work in parallel, so the clock counts the
// working jobs and runs while any is: overlapping work counts once. Calling an end more than once counts once.
// When the time is already used up (the last working job ended just as its timer fired), Begin ends the run before
// it returns, so the job sees the run is over before its first step.
func (c *workClock) Begin() (end func()) {
	if c == nil {
		return func() {}
	}
	c.mu.Lock()
	c.working++
	usedUp := false
	if c.working == 1 && !c.expired {
		if c.used >= c.limit {
			c.expired, usedUp = true, true
			c.stopTimer()
		} else {
			c.since = c.now()
			c.arm()
		}
	}
	c.mu.Unlock()
	if usedUp {
		c.cancel(runDeadline{c.limit})
	}
	var once sync.Once
	return func() { once.Do(c.end) }
}

func (c *workClock) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.working--
	if c.working == 0 && !c.expired {
		c.used += c.now().Sub(c.since)
		c.stopTimer()
	}
}

// left is the working time that remains. It is negative once the limit is passed.
func (c *workClock) left() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	used := c.used
	if c.working > 0 && !c.expired {
		used += c.now().Sub(c.since)
	}
	return c.limit - used
}

// stop stops the timer for good: the session is closing.
func (c *workClock) stop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expired = true
	c.stopTimer()
}

// arm sets the timer to the time that remains. The caller holds mu, the clock is running and time remains.
func (c *workClock) arm() {
	c.stopTimer()
	g := c.gen
	c.timer = time.AfterFunc(c.limit-c.used, func() { c.fire(g) })
}

func (c *workClock) stopTimer() {
	c.gen++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

// fire ends the run, unless the timer that called it was stopped or replaced after it was set: the last working
// job may end just as its timer fires, and with nothing working the deadline must not fall (design §4.8.5).
func (c *workClock) fire(gen int) {
	c.mu.Lock()
	if gen != c.gen || c.expired || c.working == 0 {
		c.mu.Unlock()
		return
	}
	c.expired = true
	c.timer = nil
	c.mu.Unlock()
	c.cancel(runDeadline{c.limit})
}
