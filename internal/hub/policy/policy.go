// Package policy decides what the hub does with its runs (plan 4 and 12.2). It is pure: Step takes a snapshot of
// the runs and one event and returns decisions; Apply says what one decision does to one run. There is no I/O, no
// clock and no randomness here, so every rule has a table test and a property test.
//
// The rules of slice 1:
//
//   - Dispatch every waiting run, up to Cap active runs per hub (default 6). The order is held runs first, then FIFO
//     by submit time. With Settings.Fair the order is the one of slice 2 (fair.go): held, reuse, then normal runs by
//     fair share across repos, with aging; and the heavy lane is given out by NextTurn in that same order.
//   - A newer push to a branch supersedes the older runs of that branch that have another tree: a waiting run is
//     dropped, a running one is interrupted unless Settings.KeepRunning is set. Never on the default branch.
//   - A run with the tree of the newest push is not cancelled. A run with the same tree in the same repo attaches to
//     an existing run and takes its result.
//   - A verdict of not-tested requeues the run once for each reason; the second time for a reason ends it.
//   - A hub restart puts active runs back in the queue, at most 3 times per run.
//   - A run that is done never changes.
package policy

import (
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// DefaultCap is the number of runs one hub works on at once (Proposed in the plan; it bounds workspace volumes).
const DefaultCap = 6

// MaxRestarts is how often a run may be interrupted by a hub restart before it ends in error.
const MaxRestarts = 3

// MaxAttempts is how often one run may be requeued after not-tested verdicts, over all reasons, before it ends as
// not tested.
const MaxAttempts = 3

// Settings are the knobs the hub passes in.
type Settings struct {
	Cap         int  // active runs allowed; 0 means DefaultCap
	KeepRunning bool // a newer push does not interrupt a run that already started (hub.yml)
	Paused      bool // dispatch nothing (Docker down, disk low); everything else still works
	// Fair turns on the order of slice 2 (plan 4.2): held, then reuse, then normal runs by fair share across repos,
	// with aging, and the hub's own gate on the heavy lane. The zero value is the order of slice 1: held first, then
	// oldest first. hub.yml `policy: fifo` is that.
	Fair bool
	// Aging is how long a normal run waits before it goes ahead of the other normal runs; 0 means DefaultAging.
	Aging time.Duration
	// HeavyLane is how many heavy jobs may run at once, as the scheduler's store reads it (user config heavy-lane,
	// 1 to 8). The hub's gate grants that many turns, and the expected wait counts that many places. 0 means 1.
	HeavyLane int
	// NoGate is set when the user's scheduler is off: no heavy job takes a turn or a ticket, so the hub has no heavy
	// lane to order and shows no place or wait for it.
	NoGate bool
	// Live lists the runs whose worker has not returned. A run that is no longer active (it was superseded or
	// cancelled just now) but whose worker is still stopping still uses the machine, so it holds a slot.
	Live map[string]bool
}

// DefaultAging is how long a normal run waits before aging puts it ahead of fair share (Proposed in plan 4.2).
const DefaultAging = 30 * time.Minute

// DefaultSettings returns the defaults of the policy functions (the slice 1 order). hub.yml's defaults are in
// internal/hub/config.
func DefaultSettings() Settings { return Settings{Cap: DefaultCap} }

func (s Settings) aging() time.Duration {
	if s.Aging <= 0 {
		return DefaultAging
	}
	return s.Aging
}

// Width is the number of turns on the heavy lane the hub gives out at once.
func (s Settings) Width() int {
	if s.HeavyLane <= 0 {
		return 1
	}
	return s.HeavyLane
}

func (s Settings) cap() int {
	if s.Cap <= 0 {
		return DefaultCap
	}
	return s.Cap
}

// Event is something that happened. The engine has already written its effect to disk before it asks.
type Event interface{ event() }

type (
	// Submitted: a new queued run is in the snapshot.
	Submitted struct{}
	// Started: the worker finished preparing run RunID and its jobs begin.
	Started struct{ RunID string }
	// Finished: the worker returned Verdict for run RunID.
	Finished struct {
		RunID   string
		Verdict api.Verdict
	}
	// Cancel: the owner cancels run RunID.
	Cancel struct{ RunID string }
	// BranchDeleted: a branch was deleted from this machine.
	BranchDeleted struct{ CommonDir, Ref string }
	// Recovered: the hub just started; the snapshot is what it read from disk.
	Recovered struct{}
	// Tick: nothing happened; look for work to start.
	Tick struct{}
)

func (Submitted) event()     {}
func (Started) event()       {}
func (Finished) event()      {}
func (Cancel) event()        {}
func (BranchDeleted) event() {}
func (Recovered) event()     {}
func (Tick) event()          {}

// Op is what a decision does.
type Op string

const (
	OpDispatch  Op = "dispatch"  // queued -> preparing
	OpStart     Op = "start"     // preparing -> running
	OpRequeue   Op = "requeue"   // active -> queued
	OpFinish    Op = "finish"    // queued, preparing or running -> posting, with an outcome
	OpInterrupt Op = "interrupt" // like finish, and the worker of a running run must stop
	OpAttach    Op = "attach"    // queued run takes the result of run By
	OpRelease   Op = "release"   // an attached run waits for its own turn again
	OpDone      Op = "done"      // posting -> done; the engine issues it, Step never does
)

// Decision is one change to one run. The engine applies decisions in order.
type Decision struct {
	Op      Op
	RunID   string
	Outcome api.Outcome // finish, interrupt
	Reason  string      // finish, requeue: a machine key
	Detail  string      // finish: the text of the final status
	By      string      // attach: the host run's id; finish with outcome superseded: the newer sha
	Restart bool        // requeue: the hub restarted, not a verdict
}

// Step returns the decisions for one event, in the order to apply them. It reads runs and does not change them.
//
// The order inside Step: the event's own effect first; then the rules that hold after any event (supersede, attach,
// results for attached runs), until nothing more applies; then dispatch.
func Step(runs []api.Run, ev Event, set Settings, now time.Time) []Decision {
	w := &world{runs: cloneRuns(runs), now: now}
	w.add(forEvent(w.runs, ev))
	for i := 0; i < 8; i++ { // each pass is cheap; a pass with no decisions ends it
		if !w.add(settle(w.runs, set)) {
			break
		}
	}
	if !set.Paused {
		w.add(dispatch(w.runs, set, w.now))
	}
	return w.decisions
}

// world is a private copy of the snapshot that decisions are applied to as they are made.
type world struct {
	runs      []api.Run
	decisions []Decision
	now       time.Time
}

// add records decisions and applies them to the copy. It reports whether there were any.
func (w *world) add(ds []Decision) bool {
	for _, d := range ds {
		for i := range w.runs {
			if w.runs[i].ID == d.RunID {
				w.runs[i] = Apply(w.runs[i], d, w.now)
			}
		}
	}
	w.decisions = append(w.decisions, ds...)
	return len(ds) > 0
}

func cloneRuns(runs []api.Run) []api.Run {
	out := make([]api.Run, len(runs))
	for i, r := range runs {
		r.Requeued = append([]string(nil), r.Requeued...)
		out[i] = r
	}
	return out
}

func find(runs []api.Run, id string) (api.Run, bool) {
	for _, r := range runs {
		if r.ID == id {
			return r, true
		}
	}
	return api.Run{}, false
}
