package core

import (
	"context"
	"fmt"
	"reflect"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
	"github.com/koficodedat/idem/internal/status"
)

// apply writes one decision to disk and then does what it implies. The run file is written first, so a crash leaves
// either the old state or the new one; the side effects (start a worker, queue a post) are repaired by Start.
// The caller holds the lock.
func (e *Engine) apply(d policy.Decision) error {
	cur, ok := e.runs[d.RunID]
	if !ok {
		return nil
	}
	next := policy.Apply(cur, d, e.now())
	if reflect.DeepEqual(cur, next) {
		return nil
	}
	if err := e.o.Store.Save(next); err != nil {
		return fmt.Errorf("save run %s: %w", next.ID, err)
	}
	e.runs[next.ID] = next
	e.note(next, noteText(next))
	return e.after(d, cur, next)
}

func noteText(r api.Run) string {
	if r.Detail != "" {
		return r.Detail
	}
	return string(r.State)
}

// note adds a state line to the run's event log. A log that cannot be written does not stop the run.
func (e *Engine) note(r api.Run, text string) {
	e.event(api.Event{Time: e.now(), RunID: r.ID, Kind: api.EventState, State: r.State, Outcome: r.Outcome, Text: text})
}

func (e *Engine) event(ev api.Event) {
	if err := e.o.Store.AppendEvent(ev); err != nil {
		e.report(fmt.Errorf("event for %s: %w", ev.RunID, err))
	}
}

// after runs the side effects of a decision that was written.
func (e *Engine) after(d policy.Decision, prev, next api.Run) error {
	switch d.Op {
	case policy.OpDispatch:
		e.spawn(next)
	case policy.OpStart:
		return e.post(next, api.PostRunning, "running")
	case policy.OpFinish, policy.OpInterrupt:
		e.stopWorker(next.ID)
		if e.o.OnEnded != nil {
			e.o.OnEnded(next)
		}
		return e.postFinal(next)
	case policy.OpDone:
		return e.purge(next.ID)
	}
	return nil
}

// spawn starts the worker for a dispatched run. Its context is cancelled when the run is superseded or cancelled.
func (e *Engine) spawn(run api.Run) {
	ctx, cancel := context.WithCancel(e.root)
	e.cancels[run.ID] = cancel
	e.live[run.ID] = true
	e.gen[run.ID]++
	gen := e.gen[run.ID]
	e.o.Spawn(func() { e.execute(ctx, run, gen) })
}

func (e *Engine) stopWorker(id string) {
	if cancel := e.cancels[id]; cancel != nil {
		cancel()
		delete(e.cancels, id)
	}
}

// post queues a pending status for each GitHub remote. A reuse run posts no pending: its standing success stays.
func (e *Engine) post(run api.Run, kind api.PostKind, text string) error {
	_, err := e.postShown(run, kind, text)
	return err
}

// postShown is post, and says whether the text is on the run's status line now: it was written, or it was already
// there. A post held back by the limits of progress.go is not.
func (e *Engine) postShown(run api.Run, kind api.PostKind, text string) (bool, error) {
	if run.Class == api.ClassReuse {
		return false, nil
	}
	es := e.linked(run, entriesFor(run, kind, api.PostPending, text, targets(run)))
	shown := true
	if e.o.Settings.Fair { // progress: only what is new, numbered, and bounded (progress.go)
		var err error
		if es, shown, err = e.sequenced(es); err != nil {
			return false, err
		}
	}
	if err := e.enqueue(es); err != nil {
		return false, err
	}
	if e.o.Settings.Fair {
		for _, x := range es {
			x.Created = e.now()
			e.noteTold(x)
		}
	}
	return shown, nil
}

func (e *Engine) postQueued(run api.Run) error {
	if run.State != api.StateQueued {
		return nil
	}
	if e.o.Settings.Fair {
		return e.refreshLine(run.ID)
	}
	text := "queued"
	if p := policy.Info(e.snapshot(), run.ID).Position; p > 0 {
		text = fmt.Sprintf("queued #%d", p)
	}
	if why := e.pauseText(); why != "" {
		text = status.PausedText(why)
	}
	return e.post(run, api.PostQueued, text)
}

// postFinal queues the run's final status. Writing it twice is harmless (same ids). A run with nothing to post to
// is done at once.
func (e *Engine) postFinal(run api.Run) error {
	es := e.linked(run, entriesFor(run, api.PostFinal, finalState(run.Outcome), run.Detail, finalTargets(run)))
	if err := e.enqueue(es); err != nil {
		return err
	}
	return e.completeIfDelivered(run.ID)
}

// linked puts the run page's link on the entries, when the page is on. The link is stored with the entry: one that waits
// in the outbox across a restart of the hub is delivered with the address it was made with, which may be a port this
// hub no longer holds (page-port changed, or the page is off now). That is accepted: a status is a record of its time.
func (e *Engine) linked(run api.Run, es []api.OutboxEntry) []api.OutboxEntry {
	if e.o.PageURL == nil {
		return es
	}
	for i := range es {
		es[i].TargetURL = e.o.PageURL(run.ID)
	}
	return es
}

// enqueue writes the entries. A newer run's post may retire an older run's final post; that run can then end.
func (e *Engine) enqueue(es []api.OutboxEntry) error {
	for _, x := range es {
		if err := e.outbox.Enqueue(x); err != nil {
			return fmt.Errorf("outbox %s: %w", x.ID, err)
		}
	}
	return e.endRetired()
}

// endRetired lets the runs whose final post was retired end. The caller holds the lock.
func (e *Engine) endRetired() error {
	for _, id := range e.outbox.TakeRetired() {
		if err := e.completeIfDelivered(id); err != nil {
			return err
		}
	}
	return nil
}

// completeIfDelivered moves a posting run to done once every final post is delivered.
func (e *Engine) completeIfDelivered(id string) error {
	run, ok := e.runs[id]
	if !ok || run.State != api.StatePosting {
		return nil
	}
	es, err := e.outbox.Entries()
	if err != nil {
		return err
	}
	got := 0
	for _, x := range es {
		if x.RunID == id && x.Final() && x.Delivered {
			got++
		}
	}
	if got < len(finalTargets(run)) {
		return nil
	}
	return e.apply(policy.Decision{Op: policy.OpDone, RunID: id})
}

// purge removes the outbox files of a run that is done.
func (e *Engine) purge(id string) error {
	return e.outbox.Remove(func(x api.OutboxEntry) bool { return x.RunID == id })
}

// delivered is the outbox's callback for an accepted status.
func (e *Engine) delivered(x api.OutboxEntry) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.event(api.Event{Time: e.now(), RunID: x.RunID, Kind: api.EventPost, Text: fmt.Sprintf("%s %s posted to %s/%s", x.Kind, x.State, x.Owner, x.Repo)})
	if x.Final() {
		e.report(e.completeIfDelivered(x.RunID))
	}
}
