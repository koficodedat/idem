package postdeploy

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrTargetTimeout is the cause of a Clock's contexts once the target's time is used up.
var ErrTargetTimeout = errors.New("target timeout")

// Clock is a target's timeout (design §4.9 Time): d of running time, waits and jobs together, leaving out the
// time spent waiting for an exclusive lock or for room on the machine. It starts with the first Context call.
type Clock struct {
	mu      sync.Mutex
	now     func() time.Time
	d       time.Duration
	used    time.Duration // running time before since
	since   time.Time     // when the clock last started running
	started bool
	paused  int // open pauses
	expired bool
	timer   *time.Timer
	gen     int // bumped whenever the timer is stopped or set, so a stale firing does nothing
	cancels []context.CancelCauseFunc
}

// NewClock returns a stopped clock with d of running time. now reads the time; time.Now outside tests. The clock
// ends its contexts with a real timer, so now only decides how much time a pause leaves.
func NewClock(d time.Duration, now func() time.Time) *Clock {
	if now == nil {
		now = time.Now
	}
	return &Clock{now: now, d: d}
}

// Pause stops the clock until the returned resume is called. It is runner.Options.Pause. Parallel jobs call it
// concurrently, so pauses overlap: the clock counts the open pauses and does not run while any is open. Calling
// a resume more than once counts once.
func (c *Clock) Pause() (resume func()) {
	c.mu.Lock()
	c.paused++
	if c.paused == 1 && c.started && !c.expired {
		c.used += c.now().Sub(c.since)
		c.stopTimer()
	}
	c.mu.Unlock()
	var once sync.Once
	return func() { once.Do(c.resume) }
}

func (c *Clock) resume() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paused--
	if c.paused == 0 && c.started && !c.expired {
		c.since = c.now()
		c.arm()
	}
}

// Context returns a context of parent that ends with cause ErrTargetTimeout when the running time is used up.
// The first call starts the clock.
func (c *Clock) Context(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expired {
		cancel(ErrTargetTimeout)
		return ctx, func() { cancel(nil) }
	}
	c.cancels = append(c.cancels, cancel)
	if !c.started {
		c.started = true
		if c.paused == 0 {
			c.since = c.now()
			c.arm()
		}
	}
	return ctx, func() { cancel(nil) }
}

// left is the running time that remains.
func (c *Clock) left() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	used := c.used
	if c.started && c.paused == 0 && !c.expired {
		used += c.now().Sub(c.since)
	}
	return c.d - used
}

// arm sets the timer to the time that remains. The caller holds mu and the clock is running.
func (c *Clock) arm() {
	c.stopTimer()
	g := c.gen
	c.timer = time.AfterFunc(c.d-c.used, func() { c.fire(g) })
}

func (c *Clock) stopTimer() {
	c.gen++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

func (c *Clock) fire(gen int) {
	c.mu.Lock()
	if gen != c.gen || c.expired {
		c.mu.Unlock()
		return
	}
	c.expired = true
	cancels := c.cancels
	c.cancels = nil
	c.mu.Unlock()
	for _, cancel := range cancels {
		cancel(ErrTargetTimeout)
	}
}
