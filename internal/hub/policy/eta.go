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

// ETA is the expected time from now to the verdict of run id, which is waiting in line (Line): the median heavy work
// of the runs ahead of it, plus what the holder of the lane has left; its own light jobs run meanwhile, so the wait
// is the longer of the two; then its own heavy jobs. A run attached to another takes its host's figure. A reuse run
// has none. It is false whenever a figure it needs is not known.
func ETA(runs, line []api.Run, id string, holder *Turn, h History, now time.Time) (time.Duration, bool) {
	r, ok := find(runs, id)
	if !ok {
		return 0, false
	}
	for i := 0; r.AttachedTo != "" && i < len(runs); i++ {
		if r, ok = find(runs, r.AttachedTo); !ok {
			return 0, false
		}
	}
	if r.Class == api.ClassReuse {
		return 0, false
	}
	light, heavy, ok := h.Work(RepoName(r))
	if !ok {
		return 0, false
	}
	if heavy == 0 {
		return light, true // light jobs never wait for the heavy lane
	}
	var ahead time.Duration
	for _, x := range line {
		if x.ID == r.ID {
			break
		}
		if x.Class == api.ClassReuse {
			continue
		}
		_, hv, ok := h.Work(RepoName(x))
		if !ok {
			return 0, false
		}
		ahead += hv
	}
	if holder != nil {
		held := time.Duration(0)
		if run, ok := find(runs, holder.RunID); ok {
			p, ok := h.JobP50(RepoName(run), holder.Job)
			if !ok {
				return 0, false
			}
			held = max(p-now.Sub(holder.Since), 0)
		}
		ahead += held
	}
	return max(ahead, light) + heavy, true
}
