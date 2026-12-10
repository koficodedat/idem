package core

import (
	"context"
	"fmt"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// idlePoll is how long Serve sleeps when no post is waiting for a retry. It also bounds how late a pending post
// expires.
const idlePoll = time.Minute

// Start loads the runs from disk and repairs what a crash cut short. ctx is the engine's life: when it ends, workers
// are told to stop and their verdicts are dropped; the runs stay as they are on disk and the next Start requeues them.
//
// Repairs, in order:
//   - runs that were preparing or running go back to queued with a restart counted (policy: at most 3, then error);
//   - runs that were posting get their final status written again (same ids, so nothing is posted twice);
//   - a queued run that never got its pending post gets it;
//   - delivered posts of runs that are done are removed.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.root = ctx
	if err := e.o.Store.CleanTemp(); err != nil {
		return fmt.Errorf("clean temp files: %w", err)
	}
	runs, bad, err := e.o.Store.LoadRuns()
	if err != nil {
		return fmt.Errorf("load runs: %w", err)
	}
	for _, path := range bad {
		e.report(fmt.Errorf("quarantined unreadable file: %s", path))
	}
	e.runs = make(map[string]api.Run, len(runs))
	for _, r := range runs {
		e.runs[r.ID] = r
	}
	if err := e.handle(policy.Recovered{}); err != nil {
		return err
	}
	return e.repair()
}

// repair walks the runs once and redoes the side effects of any state a crash left half done.
func (e *Engine) repair() error {
	for _, r := range e.snapshot() {
		var err error
		switch r.State {
		case api.StateQueued:
			err = e.postQueued(r)
		case api.StatePosting:
			err = e.postFinal(r)
		case api.StateDone:
			err = e.purge(r.ID)
		}
		if err != nil {
			return err
		}
	}
	return e.sweepOrphans()
}

// sweepOrphans removes delivered posts whose run is gone from disk.
func (e *Engine) sweepOrphans() error {
	return e.outbox.Remove(func(x api.OutboxEntry) bool {
		_, ok := e.runs[x.RunID]
		return !ok && x.Delivered
	})
}

// Flush does the engine's timed work: it retries verdicts that could not be saved, then delivers the posts that are
// due. It returns when the next of either is due (zero if none waits).
func (e *Engine) Flush(ctx context.Context) (time.Time, error) {
	retry := e.retryHeld()
	next, err := e.outbox.Flush(ctx)
	e.mu.Lock()
	e.report(e.endRetired())
	e.mu.Unlock()
	return earliest(retry, next), err
}

// Nudge retries the posts of a sha now. The hub calls it when the push lands on GitHub.
func (e *Engine) Nudge(sha string) error { return e.outbox.Nudge(sha) }

// Serve delivers posts until ctx ends: it flushes, then sleeps until the next retry is due or something wakes it.
// It returns the context's error.
func (e *Engine) Serve(ctx context.Context) error {
	for {
		next, err := e.Flush(ctx)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		e.report(err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.outbox.Wake():
		case <-e.wake:
		case <-e.o.Clock.After(waitFor(next, e.now())):
		}
	}
}

// waitFor is how long to sleep until the next retry. A time in the past is not waited for; none means idlePoll.
func waitFor(next, now time.Time) time.Duration {
	if next.IsZero() {
		return idlePoll
	}
	return max(next.Sub(now), 0)
}
