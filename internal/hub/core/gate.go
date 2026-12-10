package core

import (
	"context"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// The heavy lane (plan 4.1, slice 2). With Settings.Fair the hub holds at most one heavy ticket in the scheduler's
// store, because only one of its heavy jobs is let through at a time, and it decides which: a worker asks for its
// turn through its View (Gate), and the engine gives the turn to the waiting run that policy.NextTurn names. Runs of
// `idem run` and `idem lock` still take their tickets in the store's FIFO, so the order across processes is unchanged.

// gateState is who holds the heavy lane and who waits for it. The engine's lock guards it.
type gateState struct {
	holder  *heavyTurn
	waiters []*heavyTurn
}

// heavyTurn is one heavy job's wish for the lane, and then its hold on it.
type heavyTurn struct {
	runID, job string
	since      time.Time     // when it was granted
	ready      chan struct{} // closed on the grant
	granted    bool
	ended      bool
}

// HeavyLane says which run holds the heavy lane ("" when none) and which runs wait for it, by run id, in the order
// they asked. It is for tests and the queue view.
func (e *Engine) HeavyLane() (holder string, waiting []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gate.holder != nil {
		holder = e.gate.holder.runID
	}
	for _, w := range e.gate.waiters {
		waiting = append(waiting, w.runID)
	}
	return holder, waiting
}

// heavyTurn waits for the run's turn on the heavy lane. It is the engine's side of Gate.Turn.
func (e *Engine) heavyTurn(ctx context.Context, runID, job string, wait func(string)) (func(), error) {
	e.mu.Lock()
	if err := ctx.Err(); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	t := &heavyTurn{runID: runID, job: job, ready: make(chan struct{})}
	e.gate.waiters = append(e.gate.waiters, t)
	e.grantNext()
	immediate := t.granted
	e.report(e.refreshLine()) // a working run now waits: places and waits ahead of the others change
	e.mu.Unlock()
	if !immediate && wait != nil {
		wait("waiting for its turn on the heavy lane")
	}
	select {
	case <-t.ready:
		var once sync.Once
		return func() { once.Do(func() { e.endTurn(t) }) }, nil
	case <-ctx.Done():
		e.endTurn(t) // a grant that raced the cancel is given back; a wish still waiting is dropped
		return nil, ctx.Err()
	}
}

// endTurn gives the lane back, or withdraws a wish that was never granted, and lets the next run in.
func (e *Engine) endTurn(t *heavyTurn) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.finishTurn(t)
}

// finishTurn is endTurn with the lock held.
func (e *Engine) finishTurn(t *heavyTurn) {
	if t.ended {
		return
	}
	t.ended = true
	if e.gate.holder == t {
		e.gate.holder = nil
	}
	for i, w := range e.gate.waiters {
		if w == t {
			e.gate.waiters = append(e.gate.waiters[:i], e.gate.waiters[i+1:]...)
			break
		}
	}
	e.grantNext()
	e.report(e.refreshLine())
}

// dropRunTurns frees whatever turn a run still holds or waits for. A worker returns it when its jobs end; this is for
// one that died with a turn in hand. The caller holds the lock.
func (e *Engine) dropRunTurns(runID string) {
	var mine []*heavyTurn
	if h := e.gate.holder; h != nil && h.runID == runID {
		mine = append(mine, h)
	}
	for _, w := range e.gate.waiters {
		if w.runID == runID {
			mine = append(mine, w)
		}
	}
	for _, t := range mine {
		e.finishTurn(t)
	}
}

// grantNext gives the lane to the waiting run that comes first in policy order, when it is free. The caller holds the
// lock. It records the time on the run, so the repo's last turn survives a restart; a failed write is reported and the
// order goes on in memory.
func (e *Engine) grantNext() {
	if e.gate.holder != nil || len(e.gate.waiters) == 0 {
		return
	}
	ids := make([]string, len(e.gate.waiters))
	for i, w := range e.gate.waiters {
		ids[i] = w.runID
	}
	id, ok := policy.NextTurn(e.snapshot(), ids, e.o.Settings, e.now())
	if !ok { // every waiting run is gone from the books: let the first one go, its worker is stopping
		id = ids[0]
	}
	for i, w := range e.gate.waiters {
		if w.runID != id {
			continue
		}
		e.gate.waiters = append(e.gate.waiters[:i], e.gate.waiters[i+1:]...)
		w.granted, w.since = true, e.now()
		e.gate.holder = w
		if r, ok := e.runs[id]; ok {
			r.HeavyAt = w.since
			e.runs[id] = r
			if err := e.o.Store.Save(r); err != nil {
				e.report(err)
			}
			e.note(r, "heavy lane: "+w.job)
		}
		close(w.ready)
		return
	}
}

// holderTurn is the holder in the form the expected wait reads.
func (e *Engine) holderTurn() *policy.Turn {
	if h := e.gate.holder; h != nil {
		return &policy.Turn{RunID: h.runID, Job: h.job, Since: h.since}
	}
	return nil
}

// waitingRuns lists the runs that wait for the lane, once each.
func (e *Engine) waitingRuns() []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range e.gate.waiters {
		if !seen[w.runID] {
			seen[w.runID] = true
			out = append(out, w.runID)
		}
	}
	return out
}

// gateView is the View of an engine with Settings.Fair: it adds the turn on the heavy lane and progress statuses.
type gateView struct{ *view }

var (
	_ Gate   = gateView{}
	_ Staged = gateView{}
)

func (v gateView) Turn(ctx context.Context, job string, wait func(string)) (func(), error) {
	return v.e.heavyTurn(ctx, v.id, job, wait)
}

// Stage posts "running <done>/<total> · <job>" when a job starts. The status text carries no elapsed time, so it is
// posted only when something new happened.
func (v gateView) Stage(done, total int, job string) {
	v.e.mu.Lock()
	defer v.e.mu.Unlock()
	if r, ok := v.e.runs[v.id]; ok && r.State == api.StateRunning {
		v.e.report(v.e.post(r, api.PostRunning, runningText(done, total, job)))
	}
}
