package core

import (
	"context"
	"fmt"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// execute runs the worker for one dispatched run and hands its verdict to policy. A worker that was stopped
// (superseded, cancelled, hub shutting down) is not listened to: the run's state already says how it ended, or
// Start will requeue it.
func (e *Engine) execute(ctx context.Context, run api.Run, gen uint64) {
	v := e.runWorker(ctx, run)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopWorker(run.ID)
	e.dropRunTurns(run.ID) // a worker that died holding the heavy lane must not keep it
	delete(e.live, run.ID) // from here the run's own state decides whether it holds a slot
	if e.root.Err() != nil {
		return
	}
	if e.gen[run.ID] != gen {
		return // a newer worker was started for this run; this verdict is from an attempt that is over
	}
	e.deliver(run.ID, &heldVerdict{v: v, gen: gen})
}

// runWorker calls the worker. A panic becomes an error verdict: the hub outlives any one run.
func (e *Engine) runWorker(ctx context.Context, run api.Run) (v api.Verdict) {
	defer func() {
		if p := recover(); p != nil {
			v = api.Verdict{Kind: api.VerdictError, Reason: "worker-panic", Detail: fmt.Sprintf("worker panicked: %v", p)}
		}
	}()
	vw := &view{e: e, id: run.ID}
	e.mu.Lock()
	fair := e.o.Settings.Fair
	e.mu.Unlock()
	if fair {
		return e.o.Worker.Run(ctx, run, gateView{vw}) // the worker may ask for its turn on the heavy lane
	}
	return e.o.Worker.Run(ctx, run, vw)
}

// heldVerdict is a verdict that could not be written yet. The run stays active, and so keeps its slot, and the
// write is retried from Flush with a growing wait, until it works or the run ends another way.
//
// A verdict belongs to one worker (gen). It is dropped as soon as another worker is started for the run: the run was
// requeued and dispatched again, and the old verdict says nothing about the new attempt. A verdict that was already
// applied (the requeue is saved) is marked consumed: only the rules that follow it are retried, never the verdict.
type heldVerdict struct {
	v        api.Verdict
	gen      uint64
	consumed bool
	attempts int
	due      time.Time
}

const maxVerdictWait = 30 * time.Second

// verdictWait is the wait after the given number of failed writes: 1s, 2s, 4s, ... up to 30s.
func verdictWait(attempts int) time.Duration {
	if attempts > 5 {
		return maxVerdictWait
	}
	return min(time.Second<<max(attempts-1, 0), maxVerdictWait)
}

// deliver gives the verdict to policy. If the write fails the verdict is kept for a retry. The caller holds the lock.
func (e *Engine) deliver(id string, h *heldVerdict) {
	if h.gen != e.gen[id] {
		delete(e.held, id)
		return
	}
	before := e.runs[id]
	var ev policy.Event = policy.Finished{RunID: id, Verdict: h.v}
	if h.consumed {
		ev = policy.Tick{}
	} else {
		e.provenDockerDown(h.v) // before the requeue: policy must not start the run again into the same outage
	}
	err := e.handle(ev)
	if err == nil {
		err = e.repairRun(id)
	}
	if err == nil {
		delete(e.held, id)
		return
	}
	e.report(err)
	if after, ok := e.runs[id]; ok && (after.State != before.State || after.Attempt != before.Attempt ||
		len(after.Requeued) != len(before.Requeued)) {
		h.consumed = true
	}
	h.attempts++
	h.due = e.now().Add(verdictWait(h.attempts))
	e.held[id] = h
	select { // Serve may be asleep until the outbox's next retry; this is due sooner
	case e.wake <- struct{}{}:
	default:
	}
}

// repairRun redoes the post of a run that is posting. Its first try may have failed after the run file was written.
func (e *Engine) repairRun(id string) error {
	if r, ok := e.runs[id]; ok && r.State == api.StatePosting {
		return e.postFinal(r)
	}
	return nil
}

// retryHeld tries the verdicts that are due again. It returns when the next one is due (zero when none waits).
func (e *Engine) retryHeld() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	var next time.Time
	for id, h := range e.held {
		if e.root.Err() != nil {
			break
		}
		if e.now().Before(h.due) {
			next = earliest(next, h.due)
			continue
		}
		e.deliver(id, h)
		if again, ok := e.held[id]; ok {
			next = earliest(next, again.due)
		}
	}
	return next
}

// view is the worker's window on its run.
type view struct {
	e  *Engine
	id string
}

func (v *view) Started() {
	v.e.mu.Lock()
	defer v.e.mu.Unlock()
	v.e.report(v.e.handle(policy.Started{RunID: v.id}))
}

// LogDir keeps the run's log directory on the run file. A failure is reported and the run goes on: the logs are only
// harder to find.
func (v *view) LogDir(dir string) {
	v.e.mu.Lock()
	defer v.e.mu.Unlock()
	r, ok := v.e.runs[v.id]
	if !ok || r.LogDir == dir {
		return
	}
	r.LogDir = dir
	if err := v.e.o.Store.Save(r); err != nil {
		v.e.report(fmt.Errorf("save run %s: %w", r.ID, err))
		return
	}
	v.e.runs[r.ID] = r
}

func (v *view) Progress(text string) {
	v.e.event(api.Event{Time: v.e.now(), RunID: v.id, Kind: api.EventJob, Text: text})
}
