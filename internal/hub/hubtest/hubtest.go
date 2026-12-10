// Package hubtest holds the fakes the hub's tests share: a fake clock, a scripted worker, a fake GitHub, a task
// spawner that runs on demand, and an in-memory store that can be killed at any write. Production code does not
// import it.
package hubtest

import (
	"sync"
	"time"
)

// Clock is a fake clock. Time moves only when Advance or Set is called.
type Clock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []waiter
}

type waiter struct {
	at time.Time
	ch chan time.Time
}

// NewClock starts the clock at t.
func NewClock(t time.Time) *Clock { return &Clock{now: t} }

// Now returns the fake time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After returns a channel that fires when the fake time reaches now+d.
func (c *Clock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, waiter{at: c.now.Add(d), ch: ch})
	return ch
}

// Advance moves the time forward and fires every timer that is now due.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if w.at.After(c.now) {
			kept = append(kept, w)
			continue
		}
		w.ch <- c.now
	}
	c.waiters = kept
}

// Waiting reports how many timers have not fired.
func (c *Clock) Waiting() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

// Spawner collects the tasks the engine starts and runs them when the test says so. It stands in for "go f()".
type Spawner struct {
	mu    sync.Mutex
	tasks []func()
}

// Spawn queues a task. It never runs it inline.
func (s *Spawner) Spawn(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks = append(s.tasks, f)
}

// Pending is the number of queued tasks.
func (s *Spawner) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tasks)
}

// RunNext runs the oldest task and reports whether there was one.
func (s *Spawner) RunNext() bool {
	s.mu.Lock()
	if len(s.tasks) == 0 {
		s.mu.Unlock()
		return false
	}
	f := s.tasks[0]
	s.tasks = s.tasks[1:]
	s.mu.Unlock()
	f()
	return true
}

// RunAll runs tasks, including the ones they start, until none are left.
func (s *Spawner) RunAll() {
	for s.RunNext() {
	}
}
