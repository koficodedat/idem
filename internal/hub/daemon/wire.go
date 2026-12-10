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
	h.dog.Stamp()
	n, err := h.o.Recover(rctx)
	h.dog.Stamp()
	switch {
	case err != nil:
		h.logf("recover: %v (recovered %d)", err, n)
	case n > 0:
		h.logf("recover: recovered %d leftovers of an earlier hub", n)
	}
}

// checks is hello's list: the worker's self-checks, kept for SelfCheckEvery, then Options.Checks.
func (h *proc) checks() func() []api.Check {
	if h.o.SelfCheck == nil {
		return h.o.Checks
	}
	c := &selfChecks{
		every: def(h.o.SelfCheckEvery, defaultSelfCheckEvery),
		run: func() []api.Check {
			ctx, cancel := context.WithTimeout(context.Background(), selfCheckLimit)
			defer cancel()
			return h.o.SelfCheck(ctx, h.servedDirs())
		},
	}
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

// selfChecks runs a check at most once per interval, however often it is asked for: hello is said by every client
// command, and the checks start programs.
type selfChecks struct {
	every time.Duration
	run   func() []api.Check

	mu   sync.Mutex
	at   time.Time
	last []api.Check
}

func (c *selfChecks) get() []api.Check {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() || time.Since(c.at) >= c.every {
		c.last, c.at = c.run(), time.Now()
	}
	return c.last
}
