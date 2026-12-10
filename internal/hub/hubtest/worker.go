package hubtest

import (
	"context"
	"sync"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
)

// Step is one scripted answer of a Worker. If Hold is set the worker waits for it to close (or for its context to
// end) before it answers.
type Step struct {
	Verdict api.Verdict
	Hold    chan struct{}
}

// Pass is a step that passes.
func Pass(detail string) Step {
	return Step{Verdict: api.Verdict{Kind: api.VerdictPass, Detail: detail}}
}

// Fail is a step that fails.
func Fail(detail string) Step {
	return Step{Verdict: api.Verdict{Kind: api.VerdictFailure, Detail: detail}}
}

// NotTested is a step the machine could not judge.
func NotTested(reason string) Step {
	return Step{Verdict: api.Verdict{Kind: api.VerdictNotTested, Reason: reason, Detail: reason}}
}

// Error is a step with a precondition error.
func Error(detail string) Step {
	return Step{Verdict: api.Verdict{Kind: api.VerdictError, Reason: "precondition", Detail: detail}}
}

// Worker is a scripted core.Worker. Each call for a sha takes the next step of that sha's script; when the script
// runs out, the last step repeats. A sha with no script passes.
type Worker struct {
	mu     sync.Mutex
	Script map[string][]Step
	Calls  map[string]int // calls per sha
	Log    []string       // run ids in the order they started
}

// NewWorker returns a worker with an empty script.
func NewWorker() *Worker {
	return &Worker{Script: map[string][]Step{}, Calls: map[string]int{}}
}

// On sets the script of a sha.
func (w *Worker) On(sha string, steps ...Step) *Worker {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.Script[sha] = steps
	return w
}

// Run implements core.Worker. It reports Started before it answers, like a real worker after preparing.
func (w *Worker) Run(ctx context.Context, run api.Run, view core.View) api.Verdict {
	step := w.next(run)
	view.Started()
	view.Progress("jobs started")
	if step.Hold != nil {
		select {
		case <-step.Hold:
		case <-ctx.Done():
		}
	}
	return step.Verdict
}

func (w *Worker) next(run api.Run) Step {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.Log = append(w.Log, run.ID)
	n := w.Calls[run.Sha]
	w.Calls[run.Sha] = n + 1
	steps := w.Script[run.Sha]
	if len(steps) == 0 {
		return Pass("ok")
	}
	if n >= len(steps) {
		n = len(steps) - 1
	}
	return steps[n]
}

// CallsFor is the number of times the sha was run.
func (w *Worker) CallsFor(sha string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.Calls[sha]
}
