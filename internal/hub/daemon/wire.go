package daemon

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

const (
	defaultRecoverLimit   = 30 * time.Second
	defaultSelfCheckEvery = 30 * time.Second
	selfCheckLimit        = 15 * time.Second
	maxServedDirs         = 50
)

// recover runs Options.Recover once, before the engine dispatches anything. What a hub that died left behind (its
// containers, its leases) would otherwise count against the machine until some run's own start reaped it. It is
// bounded, and stamps the watchdog around it: a Docker that hangs costs RecoverLimit, not the hub.
func (h *proc) recover(ctx context.Context) {
	if h.o.Recover == nil {
		return
	}
	limit := def(h.o.RecoverLimit, defaultRecoverLimit)
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// The pulse loop is not running yet, so stamp the watchdog here for as long as the recovery runs: the bound is the
	// limit on the work, and the watchdog's is only for a hub that is stuck.
	h.dog.Stamp()
	stamping, stopStamping := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stamping)
		t := time.NewTicker(def(h.o.WatchdogEvery, time.Second))
		defer t.Stop()
		for {
			select {
			case <-stopStamping:
				return
			case <-t.C:
				h.dog.Stamp()
			}
		}
	}()
	n, err := h.o.Recover(rctx)
	close(stopStamping)
	<-stamping
	h.dog.Stamp()
	switch {
	case err != nil:
		h.logf("recover: %v (recovered %d)", err, n)
	case n > 0:
		h.logf("recover: recovered %d leftovers of an earlier hub", n)
	}
}

// checks is hello's list: the worker's self-checks as the background refresh last left them (see selfChecks), then
// Options.Checks. Hello never runs a check: they start Docker and gh, which can take longer than the client waits for
// hello (2 s), and a hello that outlasts that reads as a wedged hub and fails a push closed. The refresh runs until ctx
// ends.
func (h *proc) checks(ctx context.Context) func() []api.Check {
	if h.o.SelfCheck == nil {
		return h.o.Checks
	}
	c := newSelfChecks(def(h.o.SelfCheckEvery, defaultSelfCheckEvery), func(ctx context.Context) []api.Check {
		ctx, cancel := context.WithTimeout(ctx, selfCheckLimit)
		defer cancel()
		return h.o.SelfCheck(ctx, h.servedDirs())
	})
	go c.refresh(ctx)
	return func() []api.Check {
		out := c.get()
		if h.o.Checks != nil {
			out = append(append([]api.Check(nil), out...), h.o.Checks()...)
		}
		return out
	}
}

// servedDirs are the git common dirs of the repositories the hub has runs for, so the self-check can look at the room
// on their volumes. Sorted, and bounded.
func (h *proc) servedDirs() []string {
	seen := map[string]bool{}
	for _, r := range h.eng.Runs() {
		if d := r.Repo.CommonDir; d != "" {
			seen[d] = true
		}
	}
	out := make([]string, 0, len(seen))
	for d := range seen {
		out = append(out, d)
	}
	sort.Strings(out)
	if len(out) > maxServedDirs {
		out = out[:maxServedDirs]
	}
	return out
}

// selfChecks keeps the worker's self-checks up to date in the background: once at start, then every interval. get
// answers at once with the last result, whatever a check in flight is doing; before the first result it says the check is
// still running, which is not a failure.
type selfChecks struct {
	every time.Duration
	run   func(context.Context) []api.Check

	mu   sync.Mutex
	last []api.Check
}

// checking is what hello says before the first self-check has finished.
var checking = []api.Check{{Name: "self-check", OK: true, Detail: "checking: the first result is not in yet"}}

func newSelfChecks(every time.Duration, run func(context.Context) []api.Check) *selfChecks {
	return &selfChecks{every: every, run: run, last: checking}
}

func (c *selfChecks) get() []api.Check {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// refresh runs the check now and then every interval until ctx ends. A check still running when ctx ends is cut short
// by it, and its answer is dropped.
func (c *selfChecks) refresh(ctx context.Context) {
	t := time.NewTicker(c.every)
	defer t.Stop()
	for {
		out := c.run(ctx)
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		c.last = out
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
