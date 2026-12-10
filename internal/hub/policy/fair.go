package policy

import (
	"sort"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// The heavy order of slice 2 (plan 4.2). One function ranks any set of runs that want the heavy lane, so the queue
// order, the places shown to people and the turn the hub gives out cannot disagree.
//
//  1. held: someone waits on the push.
//  2. reuse: live jobs only, seconds long.
//  3. normal runs that have waited Settings.Aging or more, oldest first.
//  4. the other normal runs by fair share: the repo whose last heavy turn is oldest goes next, one run per repo in
//     each round, FIFO inside a repo.
//
// "Last heavy turn" is the newest Run.HeavyAt of the repo's runs, so it survives a restart. A repo that never had a
// turn goes before one that did.

// classOf is 0 for held, 1 for reuse, 2 for normal.
func classOf(r api.Run) int {
	switch {
	case isHeld(r):
		return 0
	case r.Class == api.ClassReuse:
		return 1
	}
	return 2
}

// rankFair orders cands by the rules above. all is every run, for the repos' last turns.
func rankFair(cands, all []api.Run, set Settings, now time.Time) []api.Run {
	var held, reuse, aged, fresh []api.Run
	for _, r := range cands {
		switch classOf(r) {
		case 0:
			held = append(held, r)
		case 1:
			reuse = append(reuse, r)
		default:
			if now.Sub(r.Submitted) >= set.aging() {
				aged = append(aged, r)
			} else {
				fresh = append(fresh, r)
			}
		}
	}
	for _, g := range [][]api.Run{held, reuse, aged, fresh} {
		sort.SliceStable(g, func(i, j int) bool { return older(g[i], g[j]) })
	}
	out := append(append(append([]api.Run{}, held...), reuse...), aged...)
	return append(out, fairShare(fresh, lastTurns(all))...)
}

// lastTurns is, for each repo, the newest time one of its runs was given the heavy lane.
func lastTurns(runs []api.Run) map[string]time.Time {
	last := map[string]time.Time{}
	for _, r := range runs {
		if r.HeavyAt.After(last[r.Repo.CommonDir]) {
			last[r.Repo.CommonDir] = r.HeavyAt
		}
	}
	return last
}

// fairShare takes runs already in FIFO order and deals them out one repo at a time. Repos go in the order of their
// last turn (oldest first; the one whose first waiting run is older breaks a tie), and every round gives each repo
// that still has a run one place.
func fairShare(runs []api.Run, last map[string]time.Time) []api.Run {
	byRepo := map[string][]api.Run{}
	var repos []string
	for _, r := range runs {
		d := r.Repo.CommonDir
		if _, ok := byRepo[d]; !ok {
			repos = append(repos, d)
		}
		byRepo[d] = append(byRepo[d], r)
	}
	sort.SliceStable(repos, func(i, j int) bool {
		a, b := repos[i], repos[j]
		if !last[a].Equal(last[b]) {
			return last[a].Before(last[b])
		}
		if ha, hb := byRepo[a][0], byRepo[b][0]; ha.ID != hb.ID {
			return older(ha, hb)
		}
		return a < b
	})
	out := make([]api.Run, 0, len(runs))
	for round := 0; len(out) < len(runs); round++ {
		for _, d := range repos {
			if round < len(byRepo[d]) {
				out = append(out, byRepo[d][round])
			}
		}
	}
	return out
}

// OrderAt lists the runs that wait for a slot in the order they are dispatched. With Settings.Fair it is the order
// above; otherwise it is Order, the order of slice 1. Attached runs wait for their host and are not in the list.
func OrderAt(runs []api.Run, set Settings, now time.Time) []api.Run {
	if !set.Fair {
		return Order(runs)
	}
	var q []api.Run
	for _, r := range runs {
		if r.State == api.StateQueued && r.AttachedTo == "" {
			q = append(q, r)
		}
	}
	return rankFair(q, runs, set, now)
}

// NextTurn says which of the waiting runs gets the heavy lane next. waiting holds run ids; ids that are not runs of
// the snapshot are ignored. It reports false when nobody can have the turn.
func NextTurn(runs []api.Run, waiting []string, set Settings, now time.Time) (string, bool) {
	var cands []api.Run
	for _, id := range waiting {
		if r, ok := find(runs, id); ok && !r.State.Terminal() {
			cands = append(cands, r)
		}
	}
	if len(cands) == 0 {
		return "", false
	}
	return rankTurn(cands, runs, set, now)[0].ID, true
}

// rankTurn orders runs that want a turn: fair when set, else held first and then oldest first.
func rankTurn(cands, all []api.Run, set Settings, now time.Time) []api.Run {
	if set.Fair {
		return rankFair(cands, all, set, now)
	}
	out := append([]api.Run{}, cands...)
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := rankOf(out[i]), rankOf(out[j]); ri != rj {
			return ri < rj
		}
		return older(out[i], out[j])
	})
	return out
}

// Line is the line for the heavy lane: the working runs that wait for their turn (waiting holds their ids) and the
// queued runs, in the order they will get it. Without Settings.Fair the hub has no gate and the line is Order.
func Line(runs []api.Run, waiting []string, set Settings, now time.Time) []api.Run {
	if !set.Fair {
		return Order(runs)
	}
	var cands []api.Run
	for _, id := range waiting {
		if r, ok := find(runs, id); ok && r.State.Active() {
			cands = append(cands, r)
		}
	}
	for _, r := range runs {
		if r.State == api.StateQueued && r.AttachedTo == "" {
			cands = append(cands, r)
		}
	}
	return rankFair(cands, runs, set, now)
}
