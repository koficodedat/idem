package policy

import (
	"sort"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

func isHeld(r api.Run) bool { return r.Class == api.ClassHeld || r.DefaultBranch }

// rankOf is the dispatch class: 0 first. Held runs (someone waits on the push) go before everything else. Plan 4.2
// puts reuse runs next; that, fair share and aging are slice 2, so a reuse run is FIFO with the normal ones here.
func rankOf(r api.Run) int {
	if isHeld(r) {
		return 0
	}
	return 1
}

// Order lists the runs that wait for a slot in the order they are dispatched: held first, then oldest submission.
// Attached runs wait for their host and are not in the list.
func Order(runs []api.Run) []api.Run {
	var q []api.Run
	for _, r := range runs {
		if r.State == api.StateQueued && r.AttachedTo == "" {
			q = append(q, r)
		}
	}
	sort.SliceStable(q, func(i, j int) bool {
		if ri, rj := rankOf(q[i]), rankOf(q[j]); ri != rj {
			return ri < rj
		}
		return older(q[i], q[j])
	})
	return q
}

// dispatch starts as many waiting runs as there are free slots.
func dispatch(runs []api.Run, set Settings, now time.Time) []Decision {
	free := set.cap() - active(runs) - stopping(runs, set.Live)
	var out []Decision
	for _, r := range OrderAt(runs, set, now) {
		if len(out) >= free {
			break
		}
		out = append(out, Decision{Op: OpDispatch, RunID: r.ID})
	}
	return out
}

// stopping counts the workers that are still live although their run is not active any more.
func stopping(runs []api.Run, live map[string]bool) int {
	n := 0
	for id := range live {
		if r, ok := find(runs, id); !ok || !r.State.Active() {
			n++
		}
	}
	return n
}

func active(runs []api.Run) int {
	n := 0
	for _, r := range runs {
		if r.State.Active() {
			n++
		}
	}
	return n
}

// Positions maps each waiting run to its place in line, 1 for the next to start. An attached run has its host's
// place. Active, posting and done runs have none.
func Positions(runs []api.Run) map[string]int { return Places(runs, Order(runs)) }

// Places maps each run of line to its place, 1 for the first, and each queued run attached to one of them to its
// host's place. line is Order or Line.
func Places(runs, line []api.Run) map[string]int {
	pos := map[string]int{}
	for i, r := range line {
		pos[r.ID] = i + 1
	}
	for _, r := range runs {
		if p, ok := hostPosition(runs, r, pos); ok && r.State == api.StateQueued && r.AttachedTo != "" {
			pos[r.ID] = p
		}
	}
	return pos
}

// hostPosition follows AttachedTo to a run with a place. The walk is bounded: attach only goes to older runs.
func hostPosition(runs []api.Run, r api.Run, pos map[string]int) (int, bool) {
	for i := 0; i < len(runs) && r.AttachedTo != ""; i++ {
		h, ok := find(runs, r.AttachedTo)
		if !ok {
			return 0, false
		}
		if p, ok := pos[h.ID]; ok {
			return p, true
		}
		r = h
	}
	return 0, false
}

// QueueInfo is the input of a wait estimate: positions only. The estimate itself is slice 2.
type QueueInfo struct {
	Position int // 0 when the run is not waiting
	Waiting  int // runs in line
	Active   int // runs being worked on
}

// Info returns the queue figures for one run.
func Info(runs []api.Run, id string) QueueInfo {
	return QueueInfo{Position: Positions(runs)[id], Waiting: len(Order(runs)), Active: active(runs)}
}
