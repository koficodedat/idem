// Package report aggregates the scheduler's metrics log (design §4.8.9, §4.8.10) into the figures the owner
// decides on: per repo and job durations, queue waits, peaks and how often load got in the way. Pure.
package report

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

// Version is the JSON schema version of Report. Fields are only ever added within a version. Version 2 (0.4) drops the
// figures of 0.3's CPU grants and adds the lane, hangs, not-tested rate and what each job waited for.
const Version = 2

// Report is the aggregate.
type Report struct {
	Version int       `json:"version"`
	Since   time.Time `json:"since"`
	Until   time.Time `json:"until"`
	Repos   []Repo    `json:"repos"`
	// Hub is what the hub did with its runs (hub plan 7.4); nil when it decided none in the period.
	Hub *Hub `json:"hub,omitempty"`
}

// Repo is one repository's figures.
type Repo struct {
	Name     string `json:"name"`
	RunCount int    `json:"runs"`
	// CancelledDeadlineRate is the share of runs that limits.run cut short.
	CancelledDeadlineRate float64 `json:"cancelledDeadlineRate"`
	LoadAffectedRunRate   float64 `json:"loadAffectedRunRate"`
	// MachineBusyRate is the share of runs refused for room (enforce, limits.queue). OtherBelowMemBusy counts the
	// refused job lines where other memory alone left less than the job's memory ask: those are not idem's to fix
	// (4.8.10).
	MachineBusyRate   float64 `json:"machineBusyRate"`
	OtherBelowMemBusy int     `json:"otherBelowMemBusy"`
	// JobsNotStarted sums the jobs the run ended before they started. They are neither failures nor busy runs.
	JobsNotStarted int `json:"jobsNotStarted,omitempty"`
	// JobsCancelled counts job lines a queue limit after a failure stopped while they worked.
	JobsCancelled int `json:"jobsCancelled,omitempty"`
	// NotTested counts the runs that gave no verdict (design §7.1), and NotTestedBy splits them by why: "too slow" (a
	// job's timeout stopped it), "out of push time" (limits.run), "interrupted" (a signal), "no progress" (a hang),
	// "idem error" (idem itself failed while the step ran) or "could not start" (Docker could not start the container).
	NotTested   int            `json:"notTested,omitempty"`
	NotTestedBy map[string]int `json:"notTestedBy,omitempty"`
	Jobs        []Job          `json:"jobs"`
}

// Why a run was not tested, as the report words it.
const (
	whyTooSlow     = "too slow"
	whyInterrupted = "interrupted"
	whyOutOfTime   = "out of push time"
	whyNoProgress  = "no progress"
	whyIdemError   = "idem error"
	whyNoStart     = "could not start"
)

// notTestedWhy reads a not-tested line's reason: a hang first (a hang with the network on has no stop on 0.4.0
// lines), then its stop, then idem's own failure, else a container that could not start.
func notTestedWhy(l metrics.Line) string {
	if l.Hung {
		return whyNoProgress
	}
	switch l.Stop {
	case "timeout":
		return whyTooSlow
	case "run-deadline":
		return whyOutOfTime
	case "interrupt":
		return whyInterrupted
	case "no-progress":
		return whyNoProgress
	}
	if l.IdemErr {
		return whyIdemError
	}
	return whyNoStart
}

// Job is one job's figures over the period.
type Job struct {
	Name         string  `json:"name"`
	Runs         int     `json:"runs"`
	DurationP50S float64 `json:"durationP50S"`
	DurationP90S float64 `json:"durationP90S"`
	// WorkP50 is the median CPU work of the job's runs in core-seconds (design §4.8.9), from runs that ended by
	// themselves: a run a clock, a signal or a hang stopped did only part of its work. 0 when no run has CPU samples.
	WorkP50          float64 `json:"workCpuP50,omitempty"`
	QueueP50S        float64 `json:"queueP50S"`
	QueueP90S        float64 `json:"queueP90S"`
	PeakCPUP90       float64 `json:"peakCpuP90"`
	PeakMemP90       int64   `json:"peakMemP90"`
	OverlapRate      float64 `json:"overlapRate"`      // another idem job was running when it started
	LoadAffectedRate float64 `json:"loadAffectedRate"` // of this job's runs
	WouldDelayRate   float64 `json:"wouldDelayRate"`   // the ceiling would have made it wait

	// Lane is "heavy" or "light" as the job's latest line says, "" for a line from before 0.4. LaneDeclared says the
	// job's `heavy:` set it; otherwise it was learned from the job's CPU work (4.8.4).
	Lane         string `json:"lane,omitempty"`
	LaneDeclared bool   `json:"laneDeclared,omitempty"`
	// NotTestedRate is the share of the job's runs that gave no verdict, and NotTestedBy splits them by why, worded as
	// Repo.NotTestedBy is. Hangs counts the runs the hang rule stopped (4.8.6).
	NotTestedRate float64        `json:"notTestedRate,omitempty"`
	NotTestedBy   map[string]int `json:"notTestedBy,omitempty"`
	Hangs         int            `json:"hangs,omitempty"`
	// QueueBy is the p90 queue wait in seconds of the lines that waited for each thing. A line counts for what it
	// waited for last; one that waited for nothing it names counts for none.
	QueueBy QueueBy `json:"queueBy"`
	// HeavyLaneWaits and HeavyMemWaits count the lines of a heavy job that waited for the heavy lane and for memory.
	HeavyLaneWaits int `json:"heavyLaneWaits,omitempty"`
	HeavyMemWaits  int `json:"heavyMemWaits,omitempty"`
}

// QueueBy is the p90 queue wait in seconds, by what the job waited for (design §4.8.9).
type QueueBy struct {
	Mem   float64 `json:"mem"`
	Heavy float64 `json:"heavy"`
	Lock  float64 `json:"lock"`
}

// Build aggregates lines at or after since. until is when the report was made.
func Build(lines []metrics.Line, since, until time.Time) Report {
	r := Report{Version: Version, Since: since, Until: until, Repos: []Repo{}}
	type jobKey struct{ repo, job string }
	jobs := map[jobKey][]metrics.Line{}
	runs := map[string][]metrics.Line{}
	for _, l := range lines {
		if l.At.Before(since) {
			continue
		}
		switch l.Kind {
		case metrics.KindJob:
			k := jobKey{l.Repo, l.Job}
			jobs[k] = append(jobs[k], l)
		case metrics.KindRun:
			runs[l.Repo] = append(runs[l.Repo], l)
		}
	}
	repos := map[string]bool{}
	for k := range jobs {
		repos[k.repo] = true
	}
	for name := range runs {
		repos[name] = true
	}
	var names []string
	for n := range repos {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		rp := Repo{Name: name, RunCount: len(runs[name]), Jobs: []Job{}}
		if n := len(runs[name]); n > 0 {
			var dead, load, busy int
			for _, l := range runs[name] {
				rp.JobsNotStarted += l.JobsNotStarted
				switch l.Outcome {
				case sched.OutcomeNotTested:
					rp.NotTested++
					if rp.NotTestedBy == nil {
						rp.NotTestedBy = map[string]int{}
					}
					rp.NotTestedBy[notTestedWhy(l)]++
					if l.Stop == "run-deadline" {
						dead++ // since 0.3.2 limits.run cutting a run short is not tested, no longer cancelled-deadline
					}
				case sched.OutcomeBusy:
					busy++
				case sched.OutcomeCancelledDead:
					dead++
				case sched.OutcomeLoadAffected:
					load++
				}
			}
			rp.CancelledDeadlineRate = float64(dead) / float64(n)
			rp.LoadAffectedRunRate = float64(load) / float64(n)
			rp.MachineBusyRate = float64(busy) / float64(n)
		}
		var jn []string
		for k := range jobs {
			if k.repo == name {
				jn = append(jn, k.job)
			}
		}
		sort.Strings(jn)
		for _, j := range jn {
			ls := jobs[jobKey{name, j}]
			for _, l := range ls {
				if l.Cancelled {
					rp.JobsCancelled++
				}
				if l.Outcome == sched.OutcomeBusy && l.OtherBelowFloor { // the line's key keeps its 0.3 name
					rp.OtherBelowMemBusy++
				}
			}
			rp.Jobs = append(rp.Jobs, aggregate(j, ls))
		}
		r.Repos = append(r.Repos, rp)
	}
	r.Hub = buildHub(lines, since)
	return r
}

func aggregate(name string, ls []metrics.Line) Job {
	var j Job
	j.Name = name
	var dur, queue, cpu, mem, work []float64
	var byMem, byHeavy, byLock []float64
	var overlap, loadAff, delay, notTested int
	var latest time.Time
	for _, l := range ls {
		// Every line waited in the queue, a refusal too.
		q := float64(l.QueueMs) / 1000
		queue = append(queue, q)
		switch l.WaitedFor {
		case "mem":
			byMem = append(byMem, q)
		case "heavy":
			byHeavy = append(byHeavy, q)
		case "lock":
			byLock = append(byLock, q)
		}
		if l.Lane == string(sched.Heavy) {
			switch l.WaitedFor {
			case "heavy":
				j.HeavyLaneWaits++
			case "mem":
				j.HeavyMemWaits++
			}
		}
		if l.Lane != "" && !l.At.Before(latest) { // the latest line says the job's lane
			latest, j.Lane, j.LaneDeclared = l.At, l.Lane, l.LaneDeclared
		}
		// A machine-busy line is a refusal, and a not-started or cancelled one was stopped by the run: none is a run
		// of the job, so none counts as a run or has a duration, peak or rate to count.
		if l.Outcome == sched.OutcomeBusy || l.NotStarted || l.Cancelled {
			continue
		}
		j.Runs++
		dur = append(dur, float64(l.DurMs)/1000)
		// A job a clock or a signal stopped did not finish its work: a line since 0.3.2 has a stop, an older one only
		// timedOut. A hang with the network off is a failure with no stop, but hung.
		if w := l.Work(); w > 0 && l.Stop == "" && !l.TimedOut && !l.Hung {
			work = append(work, w)
		}
		if l.Hung {
			j.Hangs++
		}
		if l.Outcome == sched.OutcomeNotTested {
			notTested++
			if j.NotTestedBy == nil {
				j.NotTestedBy = map[string]int{}
			}
			j.NotTestedBy[notTestedWhy(l)]++
		}
		if l.PeakCPU > 0 || l.PeakMem > 0 {
			cpu = append(cpu, l.PeakCPU)
			mem = append(mem, float64(l.PeakMem))
		}
		if l.Leases > 0 {
			overlap++
		}
		if l.Outcome == sched.OutcomeLoadAffected {
			loadAff++
		}
		if l.WouldDelay != "" {
			delay++
		}
	}
	j.DurationP50S, j.DurationP90S = percentile(dur, 50), percentile(dur, 90)
	j.WorkP50 = percentile(work, 50)
	j.QueueP50S, j.QueueP90S = percentile(queue, 50), percentile(queue, 90)
	j.PeakCPUP90, j.PeakMemP90 = percentile(cpu, 90), int64(percentile(mem, 90))
	if j.Runs > 0 {
		n := float64(j.Runs)
		j.OverlapRate, j.LoadAffectedRate, j.WouldDelayRate = float64(overlap)/n, float64(loadAff)/n, float64(delay)/n
		j.NotTestedRate = float64(notTested) / n
	}
	j.QueueBy = QueueBy{Mem: percentile(byMem, 90), Heavy: percentile(byHeavy, 90), Lock: percentile(byLock, 90)}
	return j
}

// percentile is the nearest-rank percentile; v is not modified. 0 for no data.
func percentile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	rank := int(math.Ceil(p / 100 * float64(len(s))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(s) {
		rank = len(s)
	}
	return s[rank-1]
}

// ParseSince reads "7d", "36h", "2w", "90m".
func ParseSince(s string) (time.Duration, error) {
	if len(s) < 2 {
		return 0, fmt.Errorf("--since %q: use a number and a unit, like 7d, 36h, 2w or 90m", s)
	}
	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("--since %q: use a positive number and a unit, like 7d", s)
	}
	unit := map[byte]time.Duration{'m': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}[s[len(s)-1]]
	if unit == 0 {
		return 0, fmt.Errorf("--since %q: unit must be m, h, d or w", s)
	}
	return time.Duration(n) * unit, nil
}

// Text is the human report.
func (r Report) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "idem report · %s to %s\n", r.Since.Local().Format("2006-01-02 15:04"), r.Until.Local().Format("2006-01-02 15:04"))
	if len(r.Repos) == 0 && r.Hub == nil {
		b.WriteString("\nno measurements in this period\n")
		return b.String()
	}
	for _, rp := range r.Repos {
		fmt.Fprintf(&b, "\n%s · %d runs · cancelled at the deadline %s · load-affected %s", rp.Name, rp.RunCount, pct(rp.CancelledDeadlineRate), pct(rp.LoadAffectedRunRate))
		if rp.MachineBusyRate > 0 {
			fmt.Fprintf(&b, " · machine-busy %s (%d with other memory alone leaving too little)", pct(rp.MachineBusyRate), rp.OtherBelowMemBusy)
		}
		if rp.JobsNotStarted > 0 {
			fmt.Fprintf(&b, " · %d jobs not started", rp.JobsNotStarted)
		}
		if rp.NotTested > 0 {
			fmt.Fprintf(&b, " · %d not tested: %s", rp.NotTested, notTestedText(rp.NotTestedBy))
		}
		b.WriteString("\n")
		fmt.Fprintf(&b, "  %-14s %-6s %5s %9s %9s %9s %9s %8s %8s %8s %8s %8s\n", "job", "lane", "runs", "p50 s", "p90 s", "work cs", "queue p90", "peak mem", "peak cpu", "overlap", "load-aff", "delayed")
		for _, j := range rp.Jobs {
			fmt.Fprintf(&b, "  %-14s %-6s %5d %9.0f %9.0f %9s %9.0f %9s %8.1f %8s %8s %8s\n", j.Name, orDash(j.Lane), j.Runs, j.DurationP50S, j.DurationP90S, workText(j.WorkP50), j.QueueP90S,
				gib(j.PeakMemP90), j.PeakCPUP90, pct(j.OverlapRate), pct(j.LoadAffectedRate), pct(j.WouldDelayRate))
		}
		for _, j := range rp.Jobs {
			if parts := j.notes(); len(parts) > 0 {
				fmt.Fprintf(&b, "  %s %s: %s\n", rp.Name, j.Name, strings.Join(parts, " · "))
			}
		}
	}
	if r.Hub != nil {
		r.Hub.text(&b)
	}
	return b.String()
}

func pct(v float64) string { return fmt.Sprintf("%.0f%%", v*100) }

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// notes are the parts of a job's detail line: its lane and where it came from, hangs, runs not tested, what it waited
// for and how often a heavy job waited. A part with nothing to say is left out.
func (j Job) notes() []string {
	var parts []string
	switch {
	case j.Lane == "":
	case j.LaneDeclared:
		parts = append(parts, j.Lane+" (declared)")
	default:
		parts = append(parts, j.Lane+" (learned)")
	}
	if j.Hangs > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", j.Hangs, plural(j.Hangs, "hang", "hangs")))
	}
	if n := sumBy(j.NotTestedBy); n > 0 {
		parts = append(parts, fmt.Sprintf("%d not tested (%s): %s", n, pct(j.NotTestedRate), notTestedText(j.NotTestedBy)))
	}
	var waits []string
	for _, w := range []struct {
		name string
		s    float64
	}{{"memory", j.QueueBy.Mem}, {"heavy lane", j.QueueBy.Heavy}, {"lock", j.QueueBy.Lock}} {
		if w.s > 0 {
			waits = append(waits, fmt.Sprintf("%s p90 %.0f s", w.name, w.s))
		}
	}
	if len(waits) > 0 {
		parts = append(parts, "waited for: "+strings.Join(waits, ", "))
	}
	if j.HeavyLaneWaits > 0 || j.HeavyMemWaits > 0 {
		parts = append(parts, fmt.Sprintf("heavy waits: %d for the lane, %d for memory", j.HeavyLaneWaits, j.HeavyMemWaits))
	}
	return parts
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func sumBy(by map[string]int) int {
	var n int
	for _, c := range by {
		n += c
	}
	return n
}

// workText is a median CPU work in core-seconds, "-" when unknown.
func workText(cs float64) string {
	if cs <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f", cs)
}

// notTestedText is "too slow" when every not-tested run had one reason, else "2 too slow, 1 interrupted".
func notTestedText(by map[string]int) string {
	if len(by) == 1 {
		for why := range by {
			return why
		}
	}
	var parts []string
	for _, why := range []string{whyTooSlow, whyOutOfTime, whyInterrupted, whyNoProgress, whyIdemError, whyNoStart} {
		if n := by[why]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, why))
		}
	}
	return strings.Join(parts, ", ")
}

func gib(n int64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }
