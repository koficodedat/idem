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
// busy moment sends only the latest text.
//
// Two kinds of change are told, with different limits. A queued line moves all the time while a run waits, so it is
// the cheap kind: at most one post in MinQueuedGap and MaxQueuedPosts in all. Starting and a new job are news and are
// told at once, MaxRunningPosts of them. The first post of each kind always goes, so a run whose queued posts ran out
// is still told that it runs. The final status always has room, and the poster's own cap of 900 non-final statuses a
// commit stands behind these.

const (
	// MaxQueuedPosts is the most queued posts one run makes for one GitHub remote.
	MaxQueuedPosts = 20
	// MaxRunningPosts is the most running posts (started, a new job) one run makes for one GitHub remote.
	MaxRunningPosts = 10
	// MinQueuedGap is the shortest time between two queued posts of one run. A change inside it is not told; the next
	// event after it tells the place it has then.
	MinQueuedGap = 2 * time.Minute
)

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

// waits is the expected time to a verdict of every run for which the line and the metrics log say. The caller holds
// the lock.
func (e *Engine) waits(runs, line []api.Run) map[string]time.Duration {
	if !e.laneOn() || e.leaseOnLane() {
		return nil // a lease that holds or waits for the lane takes a time nobody knows: no guess is shown
	}
	return policy.ETAs(runs, line, e.holderTurns(), e.o.Settings, e.history(), e.now())
}

// Place is the run's place in line for the heavy lane, 1 for the next, or 0 when it is not waiting.
func (e *Engine) Place(id string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	runs := e.turnRuns()
	switch {
	case !e.o.Settings.Fair:
		return policy.Info(runs, id).Position
	case !e.laneOn():
		return 0
	}
	return policy.Places(runs, e.line(runs))[id]
}

// Queue is the waiting runs in the order they start, each one's place in line and each known expected wait. Without a
// heavy lane (policy: fifo) it has the order and neither places nor waits.
func (e *Engine) Queue() (queued []api.Run, place map[string]int, wait map[string]time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	runs := e.turnRuns()
	queued = policy.OrderAt(runs, e.o.Settings, e.now())
	switch {
	case !e.o.Settings.Fair:
		return queued, policy.Positions(runs), nil
	case !e.laneOn():
		return queued, map[string]int{}, map[string]time.Duration{}
	}
	line := e.line(runs)
	place, wait = policy.Places(runs, line), map[string]time.Duration{}
	all := e.waits(runs, line)
	for _, r := range queued {
		if d, ok := all[r.ID]; ok {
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
// wait shown for a run on the run. Without Settings.Fair it does nothing. A status that cannot be written for a run is
// reported and the others go on; it is returned only for the run own (the one the caller is accepting), whose caller
// must know. The caller holds the lock.
func (e *Engine) refreshLine(own string) error {
	if !e.o.Settings.Fair {
		return nil
	}
	e.forgetEnded()
	runs := e.laneRuns() // the runs only: a lease's stand-in has no status to post
	var places map[string]int
	var waits map[string]time.Duration
	if e.laneOn() {
		all := e.turnRuns() // the order the turns are given in, leases included
		line := e.line(all)
		places, waits = policy.Places(all, line), e.waits(all, line)
	}
	var ownErr error
	fail := func(r api.Run, err error) {
		if r.ID == own {
			ownErr = err
			return
		}
		e.report(err)
	}
	for _, r := range runs {
		if (r.State != api.StateQueued && r.State != api.StatePreparing) || r.Class == api.ClassReuse {
			continue
		}
		why := e.pauseText()
		held := why != "" && r.State == api.StateQueued // the hub starts no runs: the reason replaces place and wait
		if !held && (e.laneOn() && places[r.ID] == 0 || !e.laneOn() && r.State != api.StateQueued) {
			continue
		}
		d, known := waits[r.ID]
		text := queuedText(places[r.ID], d, known)
		if held {
			text, known = status.PausedText(why), false
		}
		shown, err := e.postShown(r, api.PostQueued, text)
		if err != nil {
			fail(r, err)
			continue
		}
		if shown && known && r.ETAMs == 0 {
			if err := e.noteETA(r, d); err != nil {
				fail(r, err)
			}
		}
	}
	return ownErr
}

// noteETA keeps the wait the hub first showed for the run, and when, for the report to compare with what happened. It
// does not change when later waits are shown.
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

// told is what the hub has said on one status line (a commit and a repository on GitHub, for one run), kept in memory
// so that the many events of a busy queue do not read the outbox for every waiting run.
type told struct {
	last api.OutboxEntry // the newest pending post, by kind and then Seq
	any  bool            // last is set
	n    map[api.PostKind]int
	seq  map[api.PostKind]int
	at   map[api.PostKind]time.Time // when the newest post of the kind was made
}

type toldKey struct{ run, line string }

// toldOf returns what was said on the line of x. The first call reads the outbox once, so a restart does not repeat
// what the outbox holds. The caller holds the lock.
func (e *Engine) toldOf(x api.OutboxEntry) (*told, error) {
	if e.told == nil {
		e.told = map[toldKey]*told{}
		all, err := e.o.Store.ListOutbox()
		if err != nil {
			e.told = nil
			return nil, err
		}
		for _, o := range all {
			e.noteTold(o)
		}
	}
	k := toldKey{x.RunID, x.Key()}
	if e.told[k] == nil {
		e.told[k] = newTold()
	}
	return e.told[k], nil
}

func newTold() *told {
	return &told{n: map[api.PostKind]int{}, seq: map[api.PostKind]int{}, at: map[api.PostKind]time.Time{}}
}

// noteTold adds a pending post, as written or as read back, to what its line has been told.
func (e *Engine) noteTold(o api.OutboxEntry) {
	if o.Final() {
		return
	}
	k := toldKey{o.RunID, o.Key()}
	t := e.told[k]
	if t == nil {
		t = newTold()
		e.told[k] = t
	}
	t.n[o.Kind]++
	t.seq[o.Kind] = max(t.seq[o.Kind], o.Seq)
	if o.Created.After(t.at[o.Kind]) {
		t.at[o.Kind] = o.Created
	}
	if !t.any || newerPost(o, t.last) {
		t.last, t.any = o, true
	}
}

// forgetEnded drops what is kept for runs that are gone from the books. The caller holds the lock.
func (e *Engine) forgetEnded() {
	for k := range e.told {
		if _, ok := e.runs[k.run]; !ok {
			delete(e.told, k)
		}
	}
}

// sequenced decides which entries of a progress post go out and numbers them. An entry whose text is what the run last
// said on its line is dropped. Otherwise the limits above apply, except to the first post of a kind. shown says that
// the text is on the line now: it was posted, or it was already there. The caller holds the lock.
func (e *Engine) sequenced(es []api.OutboxEntry) (out []api.OutboxEntry, shown bool, err error) {
	for _, x := range es {
		t, err := e.toldOf(x)
		if err != nil {
			return nil, false, err
		}
		if t.any && t.last.Text == x.Text && t.last.Kind == x.Kind {
			shown = true // nothing new to say
			continue
		}
		if n := t.n[x.Kind]; n > 0 {
			switch x.Kind {
			case api.PostQueued:
				if n >= MaxQueuedPosts || e.now().Sub(t.at[x.Kind]) < MinQueuedGap {
					continue
				}
			case api.PostRunning:
				if n >= MaxRunningPosts {
					continue
				}
			}
			x.Seq = t.seq[x.Kind] + 1
			x.ID = postIDSeq(x.ID, x.Seq)
		}
		out = append(out, x)
		shown = true
	}
	return out, shown, nil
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
