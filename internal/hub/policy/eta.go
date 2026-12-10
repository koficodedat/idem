package policy

import (
	"slices"
	"sort"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/metrics"
)

// The expected wait of plan 4.7. It is built only from what the metrics log says, and it is shown only when every job
// it counts has run and passed at least MinPasses times. Otherwise the answer is "wait unknown": a guess would be
// trusted. The hub records the figure it showed, and `idem report` compares it with what happened.

// MinPasses is how many passed runs each job needs before its median is used.
const MinPasses = 5

// recentRuns is how many of a repo's latest runs say which jobs the repo has.
const recentRuns = 5

// History is the part of the metrics log the estimate reads: for each repo, its jobs' median durations and lanes.
type History struct{ repos map[string]*repoHistory }

type repoHistory struct {
	jobs map[string]*jobHistory
	// names is the jobs of the biggest of the repo's latest runs. A run that reused a pass has only the live jobs, so
	// the newest run alone would hide the heavy one.
	names []string
}

type jobHistory struct {
	durs  []time.Duration // passed runs
	heavy bool            // the lane of the job's newest passed line
	at    time.Time
}

func (j *jobHistory) p50() time.Duration {
	d := slices.Clone(j.durs)
	slices.Sort(d)
	return d[(len(d)-1)/2]
}

// NewHistory reads job lines of the metrics log. Lines that are not a passed run of a job in a container (not
// started, cancelled, native, failed or not tested) are not counted.
func NewHistory(lines []metrics.Line) History {
	h := History{repos: map[string]*repoHistory{}}
	type runKey struct{ repo, run string }
	runs := map[runKey]struct {
		at    time.Time
		names map[string]bool
	}{}
	for _, l := range lines {
		if l.Kind != metrics.KindJob || l.Repo == "" || l.Job == "" || l.Native {
			continue
		}
		rh := h.repos[l.Repo]
		if rh == nil {
			rh = &repoHistory{jobs: map[string]*jobHistory{}}
			h.repos[l.Repo] = rh
		}
		k := runKey{l.Repo, l.Run}
		r := runs[k]
		if r.names == nil {
			r.names = map[string]bool{}
		}
		if l.At.After(r.at) {
			r.at = l.At
		}
		r.names[l.Job] = true
		runs[k] = r
		if l.Outcome != "pass" || l.NotStarted || l.Cancelled {
			continue
		}
		jh := rh.jobs[l.Job]
		if jh == nil {
			jh = &jobHistory{}
			rh.jobs[l.Job] = jh
		}
		jh.durs = append(jh.durs, time.Duration(l.DurMs)*time.Millisecond)
		if !l.At.Before(jh.at) {
			jh.at, jh.heavy = l.At, l.Lane == "heavy"
		}
	}
	byRepo := map[string][]runKey{}
	for k := range runs {
		byRepo[k.repo] = append(byRepo[k.repo], k)
	}
	for repo, ks := range byRepo {
		sort.Slice(ks, func(i, j int) bool {
			if !runs[ks[i]].at.Equal(runs[ks[j]].at) {
				return runs[ks[i]].at.After(runs[ks[j]].at)
			}
			return ks[i].run > ks[j].run
		})
		best := ks[0]
		for _, k := range ks[:min(recentRuns, len(ks))] {
			if len(runs[k].names) > len(runs[best].names) {
				best = k
			}
		}
		for n := range runs[best].names {
			h.repos[repo].names = append(h.repos[repo].names, n)
		}
		sort.Strings(h.repos[repo].names)
	}
	return h
}

// Work is the median time of a run of repo, split by lane: the light jobs added up and the heavy jobs added up. It is
// false when the repo has no history or any of its jobs has fewer than MinPasses passed runs.
func (h History) Work(repo string) (light, heavy time.Duration, ok bool) {
	rh := h.repos[repo]
	if rh == nil || len(rh.names) == 0 {
		return 0, 0, false
	}
	for _, n := range rh.names {
		jh := rh.jobs[n]
		if jh == nil || len(jh.durs) < MinPasses {
			return 0, 0, false
		}
		if jh.heavy {
			heavy += jh.p50()
		} else {
			light += jh.p50()
		}
	}
	return light, heavy, true
}

// JobP50 is the median time of one job of repo, with the same bar as Work.
func (h History) JobP50(repo, job string) (time.Duration, bool) {
	if rh := h.repos[repo]; rh != nil {
		if jh := rh.jobs[job]; jh != nil && len(jh.durs) >= MinPasses {
			return jh.p50(), true
		}
	}
	return 0, false
}

// Turn is the heavy job that holds the lane: whose, which job, and since when.
type Turn struct {
	RunID, Job string
	Since      time.Time
}

// RepoName is the name the metrics log files a run's lines under: the checkout's directory name.
func RepoName(r api.Run) string { return r.Repo.Name }

// ETA is the expected time from now to the verdict of run id. See ETAs.
func ETA(runs, line []api.Run, id string, holders []Turn, set Settings, h History, now time.Time) (time.Duration, bool) {
	d, ok := ETAs(runs, line, holders, set, h, now)[id]
	return d, ok
}

// The phases of one run in the forecast.
const (
	phaseQueued = iota // waits for a slot
	phaseLight         // its light jobs run
	phaseWait          // asks for the heavy lane
	phaseHeavy         // holds the heavy lane
	phaseDone
)

// node is one run in the forecast. Times are offsets from now.
type node struct {
	run          api.Run
	light, heavy time.Duration
	known        bool // the metrics log has what the forecast needs for this run
	start        int  // phase it is in now
	slot         int  // place in the order of dispatch; -1 for a run that is working
	prio         int  // place in the order for the heavy lane
	phase        int
	end          time.Duration // when its light or heavy phase ends
	done         time.Duration
}

// ETAs is the expected time from now to the verdict of every run that waits or works, as far as the metrics log says.
// It plays the next hours forward: runs take a slot in the order policy dispatches them (up to the cap); a run's
// light jobs run first; then it asks for the heavy lane, which gives its places (set.HeavyLane, each holder's median
// less what it has done) to the asking run that comes first in the order of policy; then the heavy jobs run. Runs
// that work now take part: a working run that has not asked for the lane yet will, at the end of its light jobs.
// line is Line: its working runs are the ones that already ask. A run attached to another takes its host's figure. A
// reuse run has none. A run is left out when a run that comes before it (or works) has no known time.
func ETAs(runs, line []api.Run, holders []Turn, set Settings, h History, now time.Time) map[string]time.Duration {
	atGate := map[string]bool{}
	for _, x := range line {
		if x.State.Active() {
			atGate[x.ID] = true
		}
	}
	var nodes []*node
	byID := map[string]*node{}
	add := func(n *node) {
		nodes = append(nodes, n)
		byID[n.run.ID] = n
	}
	for _, t := range holders {
		run, ok := find(runs, t.RunID)
		if !ok {
			continue // its run is gone from the books; the worker is stopping
		}
		p, known := h.JobP50(RepoName(run), t.Job)
		add(&node{run: run, known: known, start: phaseHeavy, slot: -1, end: max(p-now.Sub(t.Since), 0)})
	}
	for _, r := range runs {
		if r.AttachedTo != "" || r.Class == api.ClassReuse || byID[r.ID] != nil {
			continue
		}
		if !r.State.Active() && r.State != api.StateQueued {
			continue
		}
		n := &node{run: r, slot: -1}
		n.light, n.heavy, n.known = h.Work(RepoName(r))
		switch {
		case r.State == api.StateQueued:
			n.start = phaseQueued
		case atGate[r.ID]:
			n.start = phaseWait
		case !r.HeavyAt.IsZero():
			n.start, n.light, n.heavy = phaseLight, 0, 0 // it had its turn: it is about to be done
		default:
			n.start = phaseLight
			n.end = n.light
			if !r.Started.IsZero() {
				n.end = max(n.light-now.Sub(r.Started), 0)
			}
		}
		add(n)
	}
	free := set.cap()
	for _, n := range nodes {
		if n.start != phaseQueued {
			free--
		}
		n.phase = n.start
	}
	var cands []api.Run
	for _, n := range nodes {
		cands = append(cands, n.run)
	}
	for i, r := range rankTurn(cands, runs, set, now) {
		byID[r.ID].prio = i
	}
	var slots []*node
	for i, r := range OrderAt(runs, set, now) {
		if n := byID[r.ID]; n != nil {
			n.slot = i
			slots = append(slots, n)
		}
	}
	simulate(nodes, slots, free, set.Width())

	out := map[string]time.Duration{}
	for _, n := range nodes {
		if n.phase == phaseDone && !blocked(nodes, n) {
			out[n.run.ID] = n.done
		}
	}
	for _, r := range runs { // an attached run has its host's figure
		host := r
		for i := 0; host.AttachedTo != "" && i < len(runs); i++ {
			host, _ = find(runs, host.AttachedTo)
		}
		if d, ok := out[host.ID]; ok && r.AttachedTo != "" && r.State == api.StateQueued {
			out[r.ID] = d
		}
	}
	return out
}

// simulate plays the nodes forward until all are done. free is the number of free slots and width the places on the
// heavy lane. slots is the queued nodes in the order policy dispatches them.
func simulate(nodes, slots []*node, free, width int) {
	var t time.Duration
	for guard := 0; guard < 8*len(nodes)+16; guard++ {
		changed := false
		heavy := 0
		for _, n := range nodes {
			switch {
			case n.phase == phaseLight && n.end <= t:
				changed = true
				if n.heavy > 0 {
					n.phase = phaseWait
				} else {
					n.phase, n.done = phaseDone, n.end
					free++
				}
			case n.phase == phaseHeavy && n.end <= t:
				n.phase, n.done, changed = phaseDone, n.end, true
				free++
			}
			if n.phase == phaseHeavy {
				heavy++
			}
		}
		for _, n := range slots {
			if n.phase == phaseQueued && free > 0 {
				n.phase, n.end = phaseLight, t+n.light
				free--
				changed = true
			}
		}
		for heavy < width {
			var next *node
			for _, n := range nodes {
				if n.phase == phaseWait && (next == nil || n.prio < next.prio) {
					next = n
				}
			}
			if next == nil {
				break
			}
			next.phase, next.end = phaseHeavy, t+next.heavy
			heavy++
			changed = true
		}
		if changed {
			continue
		}
		first, found := time.Duration(0), false
		for _, n := range nodes {
			if (n.phase == phaseLight || n.phase == phaseHeavy) && (!found || n.end < first) {
				first, found = n.end, true
			}
		}
		if !found {
			return
		}
		t = max(first, t)
	}
}

// blocked says that the time of n depends on a run whose time is not known: one that works now, or one that goes
// before n for a slot or for the heavy lane.
func blocked(nodes []*node, n *node) bool {
	for _, u := range nodes {
		if u == n || u.known {
			continue
		}
		if u.start != phaseQueued || u.slot < n.slot || u.prio < n.prio {
			return true
		}
	}
	return !n.known
}
