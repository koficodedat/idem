package core

import (
	"errors"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// Pruner is what a Store offers to forget a finished run. internal/hub/store.Store and hubtest.MemStore have it.
type Pruner interface {
	DeleteRun(id string) error
	DeleteEvents(id string) error
}

// Prune forgets the runs that finished before cutoff: it removes their files and event logs and drops them from
// memory. A run that is not done is never touched, whatever its age. It returns how many it forgot. A store that
// cannot delete forgets nothing.
//
// The event log goes first. If the hub dies between the two deletes, the run file is still there and the next
// Prune finishes the job; the other order would leave a log with no run to own it.
func (e *Engine) Prune(cutoff time.Time) (int, error) {
	p, ok := e.o.Store.(Pruner)
	if !ok {
		return 0, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var errs []error
	n := 0
	for _, r := range e.snapshot() {
		if !r.State.Terminal() || !finishedBefore(r, cutoff) {
			continue
		}
		if err := p.DeleteEvents(r.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := p.DeleteRun(r.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(e.runs, r.ID)
		n++
	}
	return n, errors.Join(errs...)
}

// finishedBefore reports whether the run ended before t. A run with no end time (an old file) counts by its submit
// time.
func finishedBefore(r api.Run, t time.Time) bool {
	at := r.Ended
	if at.IsZero() {
		at = r.Submitted
	}
	return at.Before(t)
}
