package core

import (
	"fmt"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
	"github.com/koficodedat/idem/internal/status"
)

// Progress statuses (plan 4.7 and 17.2). With Settings.Fair the hub posts a new pending status when something about the
// run changed: its place in line or its expected wait, that it started, that a job began. It never posts on a timer.
// Each post of one kind and run has a Seq, and a newer one replaces an older one the poster has not delivered yet, so a
// busy moment sends only the latest text. A run has at most MaxProgressPosts of them; the final status always has room,
// and the poster's own cap of 900 non-final statuses a commit stands behind this one.

// MaxProgressPosts is the most pending posts one run makes for one GitHub remote.
const MaxProgressPosts = 40

// historyEvery is how often the metrics log is read again for the expected wait.
const historyEvery = time.Minute

func runningText(done, total int, job string) string {
	return status.RunningText(done, total, job, "", "")
}

// history returns the metrics log as the expected wait reads it, read at most once in historyEvery. The caller holds
// the lock.
func (e *Engine) history() policy.History {
	if e.o.History == nil {
		return policy.History{}
	}
	if e.histAt.IsZero() || e.now().Sub(e.histAt) >= historyEvery {
		e.hist, e.histAt = e.o.History(), e.now()
	}
	return e.hist
}

// line is the line for the heavy lane: the working runs that wait for their turn, then the queued runs. The caller
// holds the lock.
func (e *Engine) line(runs []api.Run) []api.Run {
	return policy.Line(runs, e.waitingRuns(), e.o.Settings, e.now())
}

// waitFor is the expected time to a verdict of run id, when the line and the metrics log say. The caller holds the lock.
func (e *Engine) waitFor(runs, line []api.Run, id string) (time.Duration, bool) {
	if !e.o.Settings.Fair {
		return 0, false
	}
	return policy.ETA(runs, line, id, e.holderTurn(), e.history(), e.now())
}

// Place is the run's place in line for the heavy lane, 1 for the next, or 0 when it is not waiting.
func (e *Engine) Place(id string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	runs := e.snapshot()
	if !e.o.Settings.Fair {
		return policy.Info(runs, id).Position
	}
	return policy.Places(runs, e.line(runs))[id]
}

// Queue is the waiting runs in the order they start, each one's place in line and each known expected wait.
func (e *Engine) Queue() (queued []api.Run, place map[string]int, wait map[string]time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	runs := e.snapshot()
	queued = policy.OrderAt(runs, e.o.Settings, e.now())
	if !e.o.Settings.Fair {
		return queued, policy.Positions(runs), nil
	}
	line := e.line(runs)
	place, wait = policy.Places(runs, line), map[string]time.Duration{}
	for _, r := range queued {
		if d, ok := e.waitFor(runs, line, r.ID); ok {
			wait[r.ID] = d
		}
	}
	return queued, place, wait
}

// queuedText is what a waiting run's pending status says: its place and, when known, the expected wait.
func queuedText(place int, wait time.Duration, known bool) string {
	w := ""
	if known {
		w = status.Wait(wait)
	}
	return status.QueuedText(place, w)
}

// refreshLine posts the pending status of every waiting run whose place or expected wait changed, and notes the first
// wait shown for a run on the run. Without Settings.Fair it does nothing. The caller holds the lock.
func (e *Engine) refreshLine() error {
	if !e.o.Settings.Fair {
		return nil
	}
	runs := e.snapshot()
	line := e.line(runs)
	places := policy.Places(runs, line)
	for _, r := range runs {
		if (r.State != api.StateQueued && r.State != api.StatePreparing) || places[r.ID] == 0 || r.Class == api.ClassReuse {
			continue
		}
		d, known := e.waitFor(runs, line, r.ID)
		if err := e.post(r, api.PostQueued, queuedText(places[r.ID], d, known)); err != nil {
			return err
		}
		if known && r.ETAMs == 0 {
			if err := e.noteETA(r, d); err != nil {
				return err
			}
		}
	}
	return nil
}

// noteETA keeps the wait the hub first showed for the run, for the report to compare with what happened. It does not
// change when later waits are shown.
func (e *Engine) noteETA(r api.Run, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	r.ETAMs, r.ETAAt = d.Milliseconds(), e.now()
	if err := e.o.Store.Save(r); err != nil {
		return fmt.Errorf("save run %s: %w", r.ID, err)
	}
	e.runs[r.ID] = r
	return nil
}

// sequenced numbers the entries of a progress post. An entry whose text is what the run last said on that line is
// dropped, and so is every one past MaxProgressPosts. The caller holds the lock.
func (e *Engine) sequenced(es []api.OutboxEntry) ([]api.OutboxEntry, error) {
	if len(es) == 0 {
		return nil, nil
	}
	all, err := e.o.Store.ListOutbox()
	if err != nil {
		return nil, err
	}
	var out []api.OutboxEntry
	for _, x := range es {
		var last *api.OutboxEntry
		n := 0
		for i, o := range all {
			if o.RunID != x.RunID || o.Key() != x.Key() || o.Final() {
				continue
			}
			n++
			if last == nil || newerPost(o, *last) {
				last = &all[i]
			}
		}
		if last != nil && last.Text == x.Text && last.Kind == x.Kind {
			continue // nothing new to say
		}
		if n >= MaxProgressPosts {
			continue
		}
		if last != nil && last.Kind == x.Kind {
			x.Seq = last.Seq + 1
			x.ID = postIDSeq(x.ID, x.Seq)
		}
		out = append(out, x)
	}
	return out, nil
}

// newerPost says whether a was made after b, for entries of one line: a later kind, or a later Seq of one kind.
func newerPost(a, b api.OutboxEntry) bool {
	if a.Kind.Rank() != b.Kind.Rank() {
		return a.Kind.Rank() > b.Kind.Rank()
	}
	return a.Seq > b.Seq
}

// postIDSeq adds the sequence number to an entry id built by postID.
func postIDSeq(id string, seq int) string { return fmt.Sprintf("%s.%d", id, seq) }
