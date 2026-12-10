package policy

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/metrics"
)

// The replay of plan 12.2. It feeds the runs of a metrics log through the policy with a simulated clock and a
// number of heavy slots (one on a workstation), and says what each repo's time to verdict would have been. It reads
// facts only (when a run arrived, how long each job took, which lane it was in), so the same log can be run through
// FIFO and through the fair order and the two compared.
//
// The model is plain on purpose. A run's light jobs start when it arrives and end together, after the longest of
// them. Its heavy jobs ask for the heavy lane one after the other, the first at arrival, each when the one before it
// has ended, and a granted job keeps the slot for the time the log recorded. The verdict is when the last job ends.
// Memory admission is not modeled: the log's durations already hold what the jobs took on the machine.

// Arrival is one run seen in a metrics log.
type Arrival struct {
	Repo, Run string
	At        time.Time       // when it was submitted: its run line's end minus its recorded duration
	Light     time.Duration   // the longest light job
	Heavy     []time.Duration // heavy jobs in the order they started
	// Outcome and Recorded are what the log says happened: the run's outcome and how long it took.
	Outcome  string
	Recorded time.Duration
}

// NotTested reports whether the recorded outcome is no verdict because of the machine: the run's clock, a busy
// machine or an interruption.
func (a Arrival) NotTested() bool {
	switch a.Outcome {
	case "cancelled-deadline", "machine-busy", "not-tested":
		return true
	}
	return false
}

// ArrivalsFromLog turns metrics lines into arrivals, oldest first. A run needs its run line (it says when the run
// started and how it ended) or, failing that, at least one job line.
func ArrivalsFromLog(lines []metrics.Line) []Arrival {
	type key struct{ repo, run string }
	type job struct {
		start time.Time
		dur   time.Duration
		heavy bool
	}
	runs := map[key]*Arrival{}
	jobs := map[key][]job{}
	var keys []key
	get := func(l metrics.Line) *Arrival {
		k := key{l.Repo, l.Run}
		if runs[k] == nil {
			runs[k] = &Arrival{Repo: l.Repo, Run: l.Run}
			keys = append(keys, k)
		}
		return runs[k]
	}
	for _, l := range lines {
		if l.Repo == "" || l.Run == "" {
			continue
		}
		dur := time.Duration(l.DurMs) * time.Millisecond
		switch l.Kind {
		case metrics.KindRun:
			a := get(l)
			a.At, a.Outcome, a.Recorded = l.At.Add(-dur), l.Outcome, dur
		case metrics.KindJob:
			if l.NotStarted || l.Native {
				continue
			}
			get(l)
			jobs[key{l.Repo, l.Run}] = append(jobs[key{l.Repo, l.Run}], job{l.At.Add(-dur), dur, l.Lane == "heavy"})
		}
	}
	var out []Arrival
	for _, k := range keys {
		a := runs[k]
		js := jobs[k]
		if len(js) == 0 {
			continue
		}
		sort.SliceStable(js, func(i, j int) bool { return js[i].start.Before(js[j].start) })
		if a.At.IsZero() {
			a.At = js[0].start
		}
		for _, j := range js {
			if j.heavy {
				a.Heavy = append(a.Heavy, j.dur)
			} else {
				a.Light = max(a.Light, j.dur)
			}
		}
		out = append(out, *a)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].Run < out[j].Run
	})
	return out
}

// Result is what the replay says about one run.
type Result struct {
	Arrival
	Verdict time.Time
	Waited  time.Duration // time spent waiting for the heavy lane, over all its heavy jobs
}

// ToVerdict is the time from arrival to verdict.
func (r Result) ToVerdict() time.Duration { return r.Verdict.Sub(r.At) }

// Simulate runs the arrivals through the policy set by set with the given number of heavy slots (at least 1). The
// results come back in the order of the arrivals.
func Simulate(arrivals []Arrival, set Settings, slots int) []Result {
	slots = max(slots, 1)
	type state struct {
		next    int       // the heavy job it asks for next
		readyAt time.Time // when it asks for it
		lightAt time.Time
		waited  time.Duration
		done    bool
	}
	runs := make([]api.Run, len(arrivals))
	st := make([]*state, len(arrivals))
	res := make([]Result, len(arrivals))
	index := map[string]int{}
	for i, a := range arrivals {
		runs[i] = api.Run{
			ID: fmt.Sprintf("%06d", i), Repo: api.RepoRef{CommonDir: a.Repo, Name: a.Repo}, Class: api.ClassNormal,
			State: api.StateQueued, Submitted: a.At,
		}
		index[runs[i].ID] = i
		st[i] = &state{readyAt: a.At, lightAt: a.At.Add(a.Light)}
		res[i] = Result{Arrival: a}
	}
	type slot struct {
		run   int
		until time.Time
	}
	var busy []slot
	finish := func(i int, at time.Time) {
		st[i].done = true
		runs[i].State = api.StateDone
		res[i].Verdict = at
		if st[i].lightAt.After(at) {
			res[i].Verdict = st[i].lightAt
		}
	}
	for i, a := range arrivals {
		if len(a.Heavy) == 0 {
			finish(i, a.At)
		}
	}
	now := time.Time{}
	for {
		for i, a := range arrivals { // submissions become waiting runs
			if !st[i].done && runs[i].State == api.StateQueued && !a.At.After(now) {
				runs[i].State = api.StatePreparing
			}
		}
		for k := 0; k < len(busy); { // slots that are free again
			if b := busy[k]; !b.until.After(now) {
				st[b.run].readyAt = b.until
				if st[b.run].next >= len(arrivals[b.run].Heavy) {
					finish(b.run, b.until)
				}
				busy = append(busy[:k], busy[k+1:]...)
				continue
			}
			k++
		}
		for len(busy) < slots { // grants
			var waiting []string
			for i := range runs {
				if !st[i].done && runs[i].State == api.StatePreparing && !st[i].readyAt.After(now) && st[i].next < len(arrivals[i].Heavy) {
					waiting = append(waiting, runs[i].ID)
				}
			}
			id, ok := NextTurn(runs, waiting, set, now)
			if !ok {
				break
			}
			i := index[id]
			d := max(arrivals[i].Heavy[st[i].next], time.Millisecond) // a job takes some time, so the loop moves on
			st[i].waited += now.Sub(st[i].readyAt)
			st[i].next++
			st[i].readyAt = time.Time{} // out of the line until the job ends
			runs[i].HeavyAt = now
			res[i].Waited = st[i].waited
			busy = append(busy, slot{i, now.Add(d)})
		}
		next := time.Time{}
		consider := func(t time.Time) {
			if t.After(now) && (next.IsZero() || t.Before(next)) {
				next = t
			}
		}
		for i, a := range arrivals {
			if !st[i].done {
				consider(a.At)
				if !st[i].readyAt.IsZero() {
					consider(st[i].readyAt)
				}
			}
		}
		for _, b := range busy {
			consider(b.until)
		}
		if next.IsZero() {
			break
		}
		now = next
	}
	return res
}

// RepoSummary is one repo's replay: how many runs, how many the log recorded as not tested, what time to verdict they
// took on the machine as it was (Recorded) and what the simulated order gives.
type RepoSummary struct {
	Repo        string
	Runs        int
	NotTested   int
	RecordedP50 time.Duration
	P50, P90    time.Duration
	Max         time.Duration
	WaitedP50   time.Duration
	WaitedP90   time.Duration
}

// Summarize groups results by repo, in the order of repo names.
func Summarize(rs []Result) []RepoSummary {
	by := map[string][]Result{}
	for _, r := range rs {
		by[r.Repo] = append(by[r.Repo], r)
	}
	var names []string
	for n := range by {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []RepoSummary
	for _, n := range names {
		var verdicts, waits, recorded []float64
		s := RepoSummary{Repo: n, Runs: len(by[n])}
		for _, r := range by[n] {
			verdicts = append(verdicts, float64(r.ToVerdict()))
			waits = append(waits, float64(r.Waited))
			recorded = append(recorded, float64(r.Recorded))
			if r.NotTested() {
				s.NotTested++
			}
			s.Max = max(s.Max, r.ToVerdict())
		}
		s.P50, s.P90 = dur(pct(verdicts, 0.5)), dur(pct(verdicts, 0.9))
		s.WaitedP50, s.WaitedP90 = dur(pct(waits, 0.5)), dur(pct(waits, 0.9))
		s.RecordedP50 = dur(pct(recorded, 0.5))
		out = append(out, s)
	}
	return out
}

func dur(v float64) time.Duration { return time.Duration(v) }

// pct is the p-th percentile (nearest rank) of v.
func pct(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	i := int(p*float64(len(s))+0.999999) - 1
	return s[max(0, min(i, len(s)-1))]
}

// ReplayText lays two replays of one log side by side, per repo: the order of slice 1 (fifo) and the one of slice 2.
func ReplayText(fifo, fair []RepoSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-14s %5s %9s %12s %12s %12s %12s %12s\n", "repo", "runs", "not-tested", "recorded p50", "fifo p50", "fifo p90", "fair p50", "fair p90")
	for i, f := range fifo {
		g := fair[i]
		fmt.Fprintf(&b, "%-14s %5d %9d %12s %12s %12s %12s %12s\n", f.Repo, f.Runs, f.NotTested, f.RecordedP50.Round(time.Second),
			f.P50.Round(time.Second), f.P90.Round(time.Second), g.P50.Round(time.Second), g.P90.Round(time.Second))
	}
	return b.String()
}
