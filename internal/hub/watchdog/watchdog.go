// Package watchdog is the hub's last defense against a wedged dispatch loop (plan 8): the loop stamps progress, and
// if no stamp arrives within the timeout the dog writes every goroutine's stack to the log and exits 2, so launchd
// starts a fresh hub. Clients meanwhile time out hello at 2 seconds and fail closed.
package watchdog

import (
	"context"
	"io"
	"runtime/pprof"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/core"
)

// Defaults of plan 8.
const (
	DefaultTimeout = 60 * time.Second
	DefaultEvery   = 5 * time.Second
	// DefaultDumpLimit is how long the dog waits for the goroutine dump before it exits anyway.
	DefaultDumpLimit = 3 * time.Second
	// ExitCode is what a tripped dog exits with.
	ExitCode = 2
)

// Dog trips when Stamp has not been called for Timeout. It reads time from Clock; with the real clock the reading is
// monotonic, so a sleeping Mac or a stepped wall clock does not trip it.
type Dog struct {
	Timeout time.Duration // default 60 s
	Every   time.Duration // how often Run checks; default 5 s
	Clock   core.Clock
	Dump    func()    // writes the goroutine stacks to the log
	Exit    func(int) // ends the process
	// DumpLimit bounds the wait for Dump; default 3 s.
	DumpLimit time.Duration

	mu   sync.Mutex
	last time.Time
}

func (d *Dog) timeout() time.Duration {
	if d.Timeout <= 0 {
		return DefaultTimeout
	}
	return d.Timeout
}

func (d *Dog) every() time.Duration {
	if d.Every <= 0 {
		return DefaultEvery
	}
	return d.Every
}

// Stamp says the loop made progress now.
func (d *Dog) Stamp() {
	d.mu.Lock()
	d.last = d.Clock.Now()
	d.mu.Unlock()
}

// Check trips the dog when the last stamp is too old: it dumps the goroutines, exits with ExitCode and reports true.
func (d *Dog) Check() bool {
	d.mu.Lock()
	last := d.last
	d.mu.Unlock()
	if d.Clock.Now().Sub(last) <= d.timeout() {
		return false
	}
	if d.Dump != nil {
		done := make(chan struct{})
		go func() { defer close(done); d.Dump() }()
		select { // a log that blocks must not keep a wedged hub alive
		case <-done:
		case <-time.After(d.dumpLimit()):
		}
	}
	d.Exit(ExitCode)
	return true
}

func (d *Dog) dumpLimit() time.Duration {
	if d.DumpLimit <= 0 {
		return DefaultDumpLimit
	}
	return d.DumpLimit
}

// Run checks every few seconds until ctx ends or the dog trips. It stamps first, so a slow start is not a stall.
func (d *Dog) Run(ctx context.Context) {
	d.Stamp()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.Clock.After(d.every()):
			if d.Check() {
				return
			}
		}
	}
}

// DumpGoroutines writes the stack of every goroutine to w.
func DumpGoroutines(w io.Writer) {
	_ = pprof.Lookup("goroutine").WriteTo(w, 2)
}
