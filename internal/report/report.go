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

// Version is the JSON schema version of Report. Fields are only ever added within a version.
const Version = 1

// Report is the aggregate.
type Report struct {
	Version int       `json:"version"`
	Since   time.Time `json:"since"`
	Until   time.Time `json:"until"`
	Repos   []Repo    `json:"repos"`
}

// Repo is one repository's figures.
type Repo struct {
	Name     string `json:"name"`
	RunCount int    `json:"runs"`
	// CancelledDeadlineRate is the share of runs that limits.run cut short.
	CancelledDeadlineRate float64 `json:"cancelledDeadlineRate"`
	LoadAffectedRunRate   float64 `json:"loadAffectedRunRate"`
	Jobs                  []Job   `json:"jobs"`
}

// Job is one job's figures over the period.
type Job struct {
	Name             string  `json:"name"`
	Runs             int     `json:"runs"`
	DurationP50S     float64 `json:"durationP50S"`
	DurationP90S     float64 `json:"durationP90S"`
	QueueP50S        float64 `json:"queueP50S"`
	QueueP90S        float64 `json:"queueP90S"`
	PeakCPUP90       float64 `json:"peakCpuP90"`
	PeakMemP90       int64   `json:"peakMemP90"`
	OverlapRate      float64 `json:"overlapRate"`      // another idem job was running when it started
	LoadAffectedRate float64 `json:"loadAffectedRate"` // of this job's runs
	WouldDelayRate   float64 `json:"wouldDelayRate"`   // the ceiling would have made it wait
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
			var dead, load int
			for _, l := range runs[name] {
				switch l.Outcome {
				case sched.OutcomeCancelledDead:
					dead++
				case sched.OutcomeLoadAffected:
					load++
				}
			}
			rp.CancelledDeadlineRate = float64(dead) / float64(n)
			rp.LoadAffectedRunRate = float64(load) / float64(n)
		}
		var jn []string
		for k := range jobs {
			if k.repo == name {
				jn = append(jn, k.job)
			}
		}
		sort.Strings(jn)
		for _, j := range jn {
			rp.Jobs = append(rp.Jobs, aggregate(j, jobs[jobKey{name, j}]))
		}
		r.Repos = append(r.Repos, rp)
	}
	return r
}

func aggregate(name string, ls []metrics.Line) Job {
	j := Job{Name: name, Runs: len(ls)}
	var dur, queue, cpu, mem []float64
	var overlap, loadAff, delay int
	for _, l := range ls {
		dur = append(dur, float64(l.DurMs)/1000)
		queue = append(queue, float64(l.QueueMs)/1000)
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
	j.QueueP50S, j.QueueP90S = percentile(queue, 50), percentile(queue, 90)
	j.PeakCPUP90, j.PeakMemP90 = percentile(cpu, 90), int64(percentile(mem, 90))
	n := float64(len(ls))
	j.OverlapRate, j.LoadAffectedRate, j.WouldDelayRate = float64(overlap)/n, float64(loadAff)/n, float64(delay)/n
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
	if len(r.Repos) == 0 {
		b.WriteString("\nno measurements in this period\n")
		return b.String()
	}
	for _, rp := range r.Repos {
		fmt.Fprintf(&b, "\n%s · %d runs · cancelled at the deadline %s · load-affected %s\n", rp.Name, rp.RunCount, pct(rp.CancelledDeadlineRate), pct(rp.LoadAffectedRunRate))
		fmt.Fprintf(&b, "  %-14s %5s %9s %9s %9s %9s %8s %8s %8s %8s\n", "job", "runs", "p50 s", "p90 s", "queue p90", "peak mem", "peak cpu", "overlap", "load-aff", "delayed")
		for _, j := range rp.Jobs {
			fmt.Fprintf(&b, "  %-14s %5d %9.0f %9.0f %9.0f %9s %8.1f %8s %8s %8s\n", j.Name, j.Runs, j.DurationP50S, j.DurationP90S, j.QueueP90S,
				gib(j.PeakMemP90), j.PeakCPUP90, pct(j.OverlapRate), pct(j.LoadAffectedRate), pct(j.WouldDelayRate))
		}
	}
	return b.String()
}

func pct(v float64) string { return fmt.Sprintf("%.0f%%", v*100) }

func gib(n int64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }
