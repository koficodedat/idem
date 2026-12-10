package core

import (
	"context"
	"fmt"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// execute runs the worker for one dispatched run and hands its verdict to policy. A worker that was stopped
// (superseded, cancelled, hub shutting down) is not listened to: the run's state already says how it ended, or
// Start will requeue it.
func (e *Engine) execute(ctx context.Context, run api.Run) {
	v := e.runWorker(ctx, run)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopWorker(run.ID)
	if e.root.Err() != nil {
		return
	}
	e.report(e.handle(policy.Finished{RunID: run.ID, Verdict: v}))
}

// runWorker calls the worker. A panic becomes an error verdict: the hub outlives any one run.
func (e *Engine) runWorker(ctx context.Context, run api.Run) (v api.Verdict) {
	defer func() {
		if p := recover(); p != nil {
			v = api.Verdict{Kind: api.VerdictError, Reason: "worker-panic", Detail: fmt.Sprintf("worker panicked: %v", p)}
		}
	}()
	return e.o.Worker.Run(ctx, run, &view{e: e, id: run.ID})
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

func (v *view) Progress(text string) {
	v.e.event(api.Event{Time: v.e.now(), RunID: v.id, Kind: api.EventJob, Text: text})
}
