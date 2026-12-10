package core

import (
	"context"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// The heavy lane (plan 4.1, slice 2). With Settings.Fair the hub holds at most Settings.HeavyLane heavy tickets in the
// scheduler's store (1 unless the user set heavy-lane), because only that many of its heavy jobs are let through at a
// time, and it decides which: a worker asks for its turn through its View (Gate), and the engine gives the turn to the
// waiting run that policy.NextTurn names. Runs of `idem run` and `idem lock` still take their tickets in the store's
// FIFO, so the order across processes is unchanged.

// gateState is who holds the heavy lane and who waits for it. The engine's lock guards it.
type gateState struct {
	holders []*heavyTurn
	waiters []*heavyTurn
}

// heavyTurn is one heavy job's wish for the lane, and then its hold on it.
type heavyTurn struct {
	runID, job string
	since      time.Time     // when it was granted, and then when the job started
	ready      chan struct{} // closed on the grant
	granted    bool
	started    bool // the job has its ticket and runs; the run records the time
	ended      bool
	lease      *Lease // set when the turn is a host command's lease (lease.go), not a run's job
}

// HeavyLane says which runs hold the heavy lane and which runs wait for it, by run id, in the order they were granted
// or asked. It is for tests and the queue view.
func (e *Engine) HeavyLane() (holders, waiting []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, h := range e.gate.holders {
		holders = append(holders, h.runID)
	}
	for _, w := range e.gate.waiters {
		waiting = append(waiting, w.runID)
	}
	return holders, waiting
}

// laneOn says whether the hub has a heavy lane to order and to show: the fair policy, and a scheduler that runs. With
// `scheduler: off` no heavy job takes a turn or a ticket, so a place or a wait for the lane would be made up.
func (e *Engine) laneOn() bool { return e.o.Settings.Fair && !e.o.Settings.NoGate }

// laneRuns is the snapshot with a turn that is given and not started counted as its repo's last turn, so the order
// does not give the next turn to the same repo while its job waits for its ticket. The caller holds the lock.
func (e *Engine) laneRuns() []api.Run {
	runs := e.snapshot()
	for _, h := range e.gate.holders {
		if h.started {
			continue // the run records it
		}
		for i := range runs {
			if runs[i].ID == h.runID && runs[i].HeavyAt.Before(h.since) {
				runs[i].HeavyAt = h.since
			}
		}
	}
	return runs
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
	e.report(e.refreshLine("")) // a working run now waits: places and waits ahead of the others change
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

// turnStarted is the engine's side of the scheduler's "the job has its ticket and starts". The run's last heavy turn
// is counted from here: a run that is stopped between the turn and the start did not use the lane, so its repo does
// not go to the back of the line for it. The time is kept on the run, so it survives a restart; a failed write is
// reported and the order goes on in memory.
func (e *Engine) turnStarted(runID, job string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, h := range e.gate.holders {
		if h.runID != runID || h.job != job || h.started {
			continue
		}
		h.started, h.since = true, e.now()
		if r, ok := e.runs[runID]; ok {
			r.HeavyAt = h.since
			e.runs[runID] = r
			if err := e.o.Store.Save(r); err != nil {
				e.report(err)
			}
			e.note(r, "heavy lane: "+job)
		}
		e.report(e.refreshLine("")) // the holder's time left is counted from here
		return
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
	for i, h := range e.gate.holders {
		if h == t {
			e.gate.holders = append(e.gate.holders[:i], e.gate.holders[i+1:]...)
			break
		}
	}
	for i, w := range e.gate.waiters {
		if w == t {
			e.gate.waiters = append(e.gate.waiters[:i], e.gate.waiters[i+1:]...)
			break
		}
	}
	e.grantNext()
	e.report(e.refreshLine(""))
}

// dropRunTurns frees whatever turn a run still holds or waits for. A worker returns it when its jobs end; this is for
// one that died with a turn in hand. The caller holds the lock.
func (e *Engine) dropRunTurns(runID string) {
	var mine []*heavyTurn
	for _, h := range e.gate.holders {
		if h.runID == runID {
			mine = append(mine, h)
		}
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

// grantNext gives the free places on the lane (Settings.HeavyLane) to the waiting runs that come first in policy
// order. The caller holds the lock.
func (e *Engine) grantNext() {
	for len(e.gate.holders) < e.o.Settings.Width() && len(e.gate.waiters) > 0 {
		ids := make([]string, len(e.gate.waiters))
		for i, w := range e.gate.waiters {
			ids[i] = w.runID
		}
		id, ok := policy.NextTurn(e.turnRuns(), ids, e.o.Settings, e.now())
		if !ok { // every waiting run is gone from the books: let the first one go, its worker is stopping
			id = ids[0]
		}
		for i, w := range e.gate.waiters {
			if w.runID != id {
				continue
			}
			e.gate.waiters = append(e.gate.waiters[:i], e.gate.waiters[i+1:]...)
			w.granted, w.since = true, e.now()
			e.gate.holders = append(e.gate.holders, w)
			if w.lease != nil {
				e.leases.last[w.lease.repoDir] = w.since // a lease has no run to stamp its turn on
			}
			close(w.ready)
			break
		}
	}
}

// holderTurns is the holders in the form the expected wait reads.
func (e *Engine) holderTurns() []policy.Turn {
	var out []policy.Turn
	for _, h := range e.gate.holders {
		out = append(out, policy.Turn{RunID: h.runID, Job: h.job, Since: h.since})
	}
	return out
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

// TurnStarted tells the engine the job has its ticket and starts (internal/load's TurnStarter).
func (v gateView) TurnStarted(job string) { v.e.turnStarted(v.id, job) }

// Stage posts "running <done>/<total> · <job>" when a job starts. The status text carries no elapsed time, so it is
// posted only when something new happened.
func (v gateView) Stage(done, total int, job string) {
	v.e.mu.Lock()
	defer v.e.mu.Unlock()
	if r, ok := v.e.runs[v.id]; ok && r.State == api.StateRunning {
		v.e.report(v.e.post(r, api.PostRunning, runningText(done, total, job)))
	}
}
