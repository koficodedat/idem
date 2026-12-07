package report

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func job(repo, name string, durS int, mod func(*metrics.Line)) metrics.Line {
	l := metrics.Line{V: 1, At: t0, Kind: metrics.KindJob, Repo: repo, Job: name, Run: "r", Outcome: "pass", DurMs: int64(durS) * 1000}
	if mod != nil {
		mod(&l)
	}
	return l
}

func TestPercentileNearestRank(t *testing.T) {
	v := []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	for p, want := range map[float64]float64{50: 50, 90: 90, 100: 100, 1: 10} {
		if got := percentile(v, p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
	if percentile(nil, 50) != 0 {
		t.Error("empty")
	}
	// the input is not reordered
	in := []float64{3, 1, 2}
	percentile(in, 50)
	if in[0] != 3 {
		t.Error("input sorted in place")
	}
}

func TestBuildAggregatesPerRepoAndJob(t *testing.T) {
	var ls []metrics.Line
	for i := 1; i <= 10; i++ { // e2e durations 100..1000 s
		i := i
		ls = append(ls, job("gamma", "e2e", i*100, func(l *metrics.Line) {
			l.PeakCPU, l.PeakMem = float64(i), int64(i)<<30
			l.QueueMs = int64(i) * 1000
			if i <= 3 {
				l.Leases = 1 // overlapped another idem job
			}
			if i == 10 {
				l.Outcome = "load-affected"
			}
			if i >= 9 {
				l.WouldDelay = "vm mem: over the ceiling"
			}
		}))
	}
	ls = append(ls, job("gamma", "lint", 5, nil), job("zeta", "e2e", 50, nil))
	ls = append(ls,
		metrics.Line{V: 1, At: t0, Kind: metrics.KindRun, Repo: "gamma", Outcome: "cancelled-deadline", JobsPassed: 2, JobsTotal: 3},
		metrics.Line{V: 1, At: t0, Kind: metrics.KindRun, Repo: "gamma", Outcome: "pass"})

	r := Build(ls, t0.Add(-time.Hour), t0)
	if r.Version != Version || len(r.Repos) != 2 || r.Repos[0].Name != "gamma" || r.Repos[1].Name != "zeta" {
		t.Fatalf("%+v", r)
	}
	var e2e Job
	for _, j := range r.Repos[0].Jobs {
		if j.Name == "e2e" {
			e2e = j
		}
	}
	if e2e.Runs != 10 || e2e.DurationP50S != 500 || e2e.DurationP90S != 900 || e2e.QueueP90S != 9 {
		t.Errorf("%+v", e2e)
	}
	if e2e.PeakCPUP90 != 9 || e2e.PeakMemP90 != 9<<30 {
		t.Errorf("peaks %+v", e2e)
	}
	near := func(a, b float64) bool { d := a - b; return d < 1e-9 && d > -1e-9 }
	if !near(e2e.OverlapRate, 0.3) || !near(e2e.LoadAffectedRate, 0.1) || !near(e2e.WouldDelayRate, 0.2) {
		t.Errorf("rates %+v", e2e)
	}
	if got := r.Repos[0].RunCount; got != 2 || !near(r.Repos[0].CancelledDeadlineRate, 0.5) {
		t.Errorf("run rates %+v", r.Repos[0])
	}
	if r.Repos[0].Jobs[0].Name != "e2e" || r.Repos[0].Jobs[1].Name != "lint" {
		t.Errorf("jobs not sorted: %+v", r.Repos[0].Jobs)
	}
}

func TestBuildIgnoresLinesBeforeSince(t *testing.T) {
	old := job("a", "x", 1, func(l *metrics.Line) { l.At = t0.Add(-48 * time.Hour) })
	r := Build([]metrics.Line{old, job("a", "y", 1, nil)}, t0.Add(-time.Hour), t0)
	if len(r.Repos) != 1 || len(r.Repos[0].Jobs) != 1 || r.Repos[0].Jobs[0].Name != "y" {
		t.Errorf("%+v", r)
	}
}

func TestEmptyReportRenders(t *testing.T) {
	r := Build(nil, t0, t0)
	if !strings.Contains(r.Text(), "no measurements") {
		t.Errorf("%q", r.Text())
	}
	b, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(b), `"version":2`) || !strings.Contains(string(b), `"repos":[]`) {
		t.Errorf("%s %v", b, err)
	}
}

func TestTextShowsTheNumbersAReaderDecidesOn(t *testing.T) {
	r := Build([]metrics.Line{job("gamma", "e2e", 508, func(l *metrics.Line) { l.PeakMem = 6 << 30; l.PeakCPU = 3.5 })}, t0.Add(-time.Hour), t0)
	txt := r.Text()
	for _, want := range []string{"gamma", "e2e", "508", "6.0 GiB", "3.5"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
}

func TestParseSince(t *testing.T) {
	for in, want := range map[string]time.Duration{"7d": 7 * 24 * time.Hour, "36h": 36 * time.Hour, "2w": 14 * 24 * time.Hour, "90m": 90 * time.Minute} {
		if got, err := ParseSince(in); err != nil || got != want {
			t.Errorf("%q = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "d", "-1d", "0d", "7y", "abc"} {
		if _, err := ParseSince(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// enforceJob is an enforce-mode job line of the e2e job.
func enforceJob(durS int, mod func(*metrics.Line)) metrics.Line {
	return job("gamma", "e2e", durS, func(l *metrics.Line) {
		l.Mode = "enforce"
		if mod != nil {
			mod(l)
		}
	})
}

func e2eOf(t *testing.T, ls []metrics.Line) Job {
	t.Helper()
	r := Build(ls, t0.Add(-time.Hour), t0)
	for _, j := range r.Repos[0].Jobs {
		if j.Name == "e2e" {
			return j
		}
	}
	t.Fatal("no e2e job")
	return Job{}
}

func TestMachineBusyRateAndOtherBelowMem(t *testing.T) {
	busy := func(below bool) metrics.Line {
		return enforceJob(0, func(l *metrics.Line) { l.Outcome = "machine-busy"; l.QueueMs = 900000; l.OtherBelowFloor = below })
	}
	ls := []metrics.Line{busy(true), busy(false), busy(true), enforceJob(30, nil)}
	run := func(out string) metrics.Line {
		return metrics.Line{V: 1, At: t0, Kind: metrics.KindRun, Repo: "gamma", Outcome: out}
	}
	ls = append(ls, run("machine-busy"), run("pass"), run("load-affected"), run("cancelled-deadline"))
	rp := Build(ls, t0.Add(-time.Hour), t0).Repos[0]
	if rp.MachineBusyRate != 0.25 || rp.OtherBelowMemBusy != 2 {
		t.Errorf("%+v", rp)
	}
	// A refusal never ran: it is not a duration of 0 s, and a refusal or deadline run is not load-affected.
	j := rp.Jobs[0]
	if j.DurationP50S != 30 || rp.LoadAffectedRunRate != 0.25 || rp.CancelledDeadlineRate != 0.25 {
		t.Errorf("%+v %+v", j, rp)
	}
}

func TestNotStartedJobsAreCountedApartFromFailures(t *testing.T) {
	ls := []metrics.Line{
		{V: 1, At: t0, Kind: metrics.KindRun, Repo: "gamma", Outcome: "cancelled-deadline", JobsTotal: 4, JobsPassed: 1, JobsNotStarted: 2},
		{V: 1, At: t0, Kind: metrics.KindRun, Repo: "gamma", Outcome: "pass", JobsTotal: 1, JobsPassed: 1},
	}
	rp := Build(ls, t0.Add(-time.Hour), t0).Repos[0]
	if rp.JobsNotStarted != 2 || rp.LoadAffectedRunRate != 0 || rp.MachineBusyRate != 0 {
		t.Errorf("%+v", rp)
	}
	if !strings.Contains(Build(ls, t0.Add(-time.Hour), t0).Text(), "2 jobs not started") {
		t.Error("text does not say it")
	}
}

func TestOldLinesGiveTheOldReport(t *testing.T) {
	b, _ := json.Marshal(Build([]metrics.Line{job("gamma", "e2e", 10, nil)}, t0.Add(-time.Hour), t0))
	if strings.Contains(string(b), "signals") || strings.Contains(string(b), "jobsNotStarted") {
		t.Errorf("%s", b)
	}
	j := e2eOf(t, []metrics.Line{job("gamma", "e2e", 10, nil)})
	if j.Lane != "" || j.NotTestedBy != nil || j.Hangs != 0 {
		t.Errorf("%+v", j)
	}
}

// A job line for a job the run stopped before it started, or that a queue limit cancelled, is not a run of the
// job: it has no duration, no peak, no hang and no not-tested count.
func TestNotStartedAndCancelledJobLinesAreLeftOutOfTheFigures(t *testing.T) {
	ls := []metrics.Line{enforceJob(30, nil), enforceJob(30, nil)}
	for i := 0; i < 4; i++ { // would pull the p50 down to 5 s if counted
		ls = append(ls, enforceJob(5, func(l *metrics.Line) { l.NotStarted, l.PeakCPU, l.Hung = true, 9, true }))
		ls = append(ls, enforceJob(0, func(l *metrics.Line) { l.Cancelled, l.PeakMem, l.Outcome = true, 1<<30, sched.OutcomeNotTested }))
	}
	ls = append(ls, metrics.Line{V: 1, At: t0, Kind: metrics.KindRun, Repo: "gamma", Outcome: "gate", JobsNotStarted: 3})
	r := Build(ls, t0.Add(-time.Hour), t0)
	j := e2eOf(t, ls)
	if j.Runs != 2 || j.PeakCPUP90 != 0 || j.PeakMemP90 != 0 || j.DurationP50S != 30 || j.Hangs != 0 || j.NotTestedRate != 0 {
		t.Errorf("%+v", j)
	}
	if rp := r.Repos[0]; rp.JobsNotStarted != 3 || rp.JobsCancelled != 4 {
		t.Errorf("%+v", rp)
	}
}

// A machine-busy line, and a job the run stopped before it started or cancelled, are not runs of the job: they are
// left out of the run count and of the run-based rates. One load-affected run that overlapped another job is 1 run,
// 100% load-affected and 100% overlap.
func TestRunsAndRatesCountOnlyRunsOfTheJob(t *testing.T) {
	ls := []metrics.Line{
		job("gamma", "e2e", 30, func(l *metrics.Line) { l.Outcome = "load-affected"; l.Leases = 1 }),
		job("gamma", "e2e", 0, func(l *metrics.Line) { l.NotStarted = true; l.Outcome = "load-affected" }),
		job("gamma", "e2e", 0, func(l *metrics.Line) { l.Cancelled = true; l.Leases = 0 }),
		job("gamma", "e2e", 0, func(l *metrics.Line) { l.Outcome = "machine-busy"; l.QueueMs = 900_000 }),
	}
	j := e2eOf(t, ls)
	if j.Runs != 1 || j.LoadAffectedRate != 1 || j.OverlapRate != 1 || j.WouldDelayRate != 0 {
		t.Errorf("%+v", j)
	}
	if j.QueueP90S != 900 { // queue waits still count every line: a refusal waited too
		t.Errorf("queue p90 %v", j.QueueP90S)
	}
	// No run at all: no rate, and the JSON still encodes.
	only := e2eOf(t, ls[1:])
	if only.Runs != 0 || only.LoadAffectedRate != 0 || only.OverlapRate != 0 {
		t.Errorf("%+v", only)
	}
	if _, err := json.Marshal(Build(ls[1:], t0.Add(-time.Hour), t0)); err != nil {
		t.Error(err)
	}
}

// The per-job line shows the median CPU work of a run in core-seconds, from workCpu, or from the mean and duration
// of a line older than it. A run a clock stopped did only part of its work and is left out; no samples shows "-".
func TestWorkPerRunIsTheMedianOfFinishedRuns(t *testing.T) {
	ls := []metrics.Line{
		job("gamma", "e2e", 400, func(l *metrics.Line) { l.WorkCPU = 1100 }),
		job("gamma", "e2e", 410, func(l *metrics.Line) { l.WorkCPU = 1170 }),
		job("gamma", "e2e", 130, func(l *metrics.Line) { l.CPUMean = 10 }), // older line: 10 cores x 130 s
		job("gamma", "e2e", 480, func(l *metrics.Line) { l.WorkCPU = 50; l.Stop = "timeout" }),
		job("gamma", "e2e", 480, func(l *metrics.Line) { l.WorkCPU = 60; l.Stop = "run-deadline" }),
		job("gamma", "unit", 10, nil),
	}
	r := Build(ls, t0.Add(-time.Hour), t0)
	by := map[string]Job{}
	for _, j := range r.Repos[0].Jobs {
		by[j.Name] = j
	}
	if by["e2e"].WorkP50 != 1170 || by["unit"].WorkP50 != 0 {
		t.Errorf("work e2e %v unit %v", by["e2e"].WorkP50, by["unit"].WorkP50)
	}
	txt := r.Text()
	if !strings.Contains(txt, "work cs") || !strings.Contains(txt, " 1170 ") {
		t.Errorf("text:\n%s", txt)
	}
}

// The repo header counts the runs that were not tested, with why.
func TestNotTestedRunsAreCountedWithTheirStop(t *testing.T) {
	run := func(stop string) metrics.Line {
		return metrics.Line{Kind: metrics.KindRun, Repo: "gamma", Run: "r", Mode: "observe", Outcome: "not-tested", Stop: stop, At: t0}
	}
	ls := []metrics.Line{run("timeout"), run("run-deadline"), job("gamma", "e2e", 10, nil)}
	r := Build(ls, t0.Add(-time.Hour), t0)
	if rp := r.Repos[0]; rp.NotTested != 2 || rp.NotTestedBy[whyTooSlow] != 1 || rp.NotTestedBy[whyOutOfTime] != 1 {
		t.Errorf("%+v", rp)
	}
	if txt := r.Text(); !strings.Contains(txt, "· 2 not tested: 1 too slow, 1 out of push time\n") {
		t.Errorf("text:\n%s", txt)
	}
	ls = append(ls, run("interrupt"), run(""))
	if txt := Build(ls, t0.Add(-time.Hour), t0).Text(); !strings.Contains(txt, "· 4 not tested: 1 too slow, 1 out of push time, 1 interrupted, 1 could not start\n") {
		t.Errorf("text:\n%s", txt)
	}
	b, _ := json.Marshal(Build([]metrics.Line{job("gamma", "e2e", 10, nil)}, t0.Add(-time.Hour), t0))
	if strings.Contains(string(b), "notTested") || strings.Contains(string(b), "workCpuP50") {
		t.Errorf("empty new figures must be omitted: %s", b)
	}
}

// A replay of a metrics log as 0.3.1 and 0.3.2 write it (design §4.8.9): runs limits.run cut short, before 0.3.2 as
// cancelled-deadline and since as not tested with stop run-deadline, both count in the deadline rate. A job a clock or
// a signal stopped, old (timedOut) or new (stop), did not finish its work: it stays out of the work per run.
func TestReplayOfAMixedMetricsLog(t *testing.T) {
	run := func(outcome, stop string) metrics.Line {
		return metrics.Line{V: 1, Kind: metrics.KindRun, Repo: "gamma", Run: "r", Mode: "observe", Outcome: outcome, Stop: stop, At: t0}
	}
	ls := []metrics.Line{
		run(sched.OutcomePass, ""),
		run(sched.OutcomeCancelledDead, ""),         // 0.3.1: the deadline cut the run short
		run(sched.OutcomeNotTested, "run-deadline"), // 0.3.2: the same, not tested
		run(sched.OutcomeNotTested, "timeout"),
		run(sched.OutcomeNotTested, "interrupt"),
		job("gamma", "e2e", 400, func(l *metrics.Line) { l.WorkCPU = 1100 }),
		job("gamma", "e2e", 420, func(l *metrics.Line) { l.WorkCPU = 1200 }),
		job("gamma", "e2e", 540, func(l *metrics.Line) { // 0.3.1: stopped at its timeout, no stop field
			l.CPUMean, l.TimedOut, l.Outcome = 10, true, sched.OutcomeLoadAffected
		}),
		job("gamma", "e2e", 30, func(l *metrics.Line) { l.WorkCPU, l.Stop, l.Outcome = 40, "interrupt", sched.OutcomeNotTested }),
		job("gamma", "e2e", 480, func(l *metrics.Line) { l.WorkCPU, l.Stop, l.Outcome = 50, "timeout", sched.OutcomeNotTested }),
	}
	rp := Build(ls, t0.Add(-time.Hour), t0).Repos[0]
	if rp.RunCount != 5 || rp.CancelledDeadlineRate < 0.399 || rp.CancelledDeadlineRate > 0.401 {
		t.Errorf("runs %d, deadline rate %v: want 5, 0.4", rp.RunCount, rp.CancelledDeadlineRate)
	}
	if rp.NotTested != 3 || rp.NotTestedBy[whyTooSlow] != 1 || rp.NotTestedBy[whyOutOfTime] != 1 || rp.NotTestedBy[whyInterrupted] != 1 {
		t.Errorf("not tested %d %v", rp.NotTested, rp.NotTestedBy)
	}
	if w := rp.Jobs[0].WorkP50; w != 1100 {
		t.Errorf("work per run %v, want 1100: the median of the two finished runs only", w)
	}
}

// heavyJob is a job line of the heavy lane the job's config declared.
func heavyJob(durS int, mod func(*metrics.Line)) metrics.Line {
	return job("gamma", "e2e", durS, func(l *metrics.Line) {
		l.Mode, l.Lane, l.LaneDeclared = "enforce", "heavy", true
		if mod != nil {
			mod(l)
		}
	})
}

// A job's lane, whether it was declared or learned, how often it hung and how often it was not tested, and why.
func TestReportLaneAndHangs(t *testing.T) {
	ls := []metrics.Line{
		heavyJob(300, nil),
		heavyJob(310, nil),
		heavyJob(320, nil),
		heavyJob(180, func(l *metrics.Line) { l.Hung, l.Stop, l.Outcome = true, "no-progress", sched.OutcomeNotTested }),
		heavyJob(200, func(l *metrics.Line) { l.Hung, l.Outcome = true, sched.OutcomeGate }), // hung, network off: a failure
	}
	j := e2eOf(t, ls)
	if j.Lane != "heavy" || !j.LaneDeclared || j.Hangs != 2 {
		t.Errorf("lane %q declared %v hangs %d", j.Lane, j.LaneDeclared, j.Hangs)
	}
	if j.NotTestedBy["no progress"] != 1 || len(j.NotTestedBy) != 1 || j.NotTestedRate != 0.2 {
		t.Errorf("not tested %v rate %v", j.NotTestedBy, j.NotTestedRate)
	}
	txt := Build(ls, t0.Add(-time.Hour), t0).Text()
	for _, want := range []string{"heavy (declared)", "2 hangs", "1 not tested (20%): no progress"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
	// A learned lane says so, and a line from before 0.4 has no lane at all.
	learned := e2eOf(t, []metrics.Line{heavyJob(300, func(l *metrics.Line) { l.LaneDeclared = false })})
	if learned.Lane != "heavy" || learned.LaneDeclared {
		t.Errorf("learned: %+v", learned)
	}
	if old := e2eOf(t, []metrics.Line{job("gamma", "e2e", 10, nil)}); old.Lane != "" || old.LaneDeclared || old.Hangs != 0 || old.NotTestedRate != 0 {
		t.Errorf("a line from before 0.4: %+v", old)
	}
}

// The queue wait is split by what the job waited for, and a heavy job's waits for the lane and for memory are counted.
func TestReportQueueByWhatItWaitedFor(t *testing.T) {
	wait := func(by string, queueS int, mod func(*metrics.Line)) metrics.Line {
		return heavyJob(60, func(l *metrics.Line) {
			l.WaitedFor, l.QueueMs = by, int64(queueS)*1000
			if mod != nil {
				mod(l)
			}
		})
	}
	ls := []metrics.Line{
		wait("mem", 4, nil), wait("mem", 8, nil),
		wait("heavy", 100, nil), wait("heavy", 300, nil), wait("heavy", 200, nil),
		wait("lock", 20, nil),
		wait("", 2, nil), // waited for nothing it names (spacing)
		wait("mem", 900, func(l *metrics.Line) { l.Outcome = sched.OutcomeBusy }), // a refusal waited too
	}
	j := e2eOf(t, ls)
	if j.QueueBy != (QueueBy{Mem: 900, Heavy: 300, Lock: 20}) {
		t.Errorf("queue by %+v", j.QueueBy)
	}
	if j.HeavyLaneWaits != 3 || j.HeavyMemWaits != 3 {
		t.Errorf("heavy waits: lane %d memory %d", j.HeavyLaneWaits, j.HeavyMemWaits)
	}
	// A light job's waits are not counted as a heavy job's.
	light := e2eOf(t, []metrics.Line{job("gamma", "e2e", 60, func(l *metrics.Line) { l.Lane, l.WaitedFor, l.QueueMs = "light", "mem", 5000 })})
	if light.HeavyMemWaits != 0 || light.QueueBy.Mem != 5 {
		t.Errorf("light: %+v", light)
	}
	if txt := Build(ls, t0.Add(-time.Hour), t0).Text(); !strings.Contains(txt, "waited for: memory p90 900 s, heavy lane p90 300 s, lock p90 20 s") ||
		!strings.Contains(txt, "heavy waits: 3 for the lane, 3 for memory") {
		t.Errorf("text:\n%s", txt)
	}
}

// Lines from 0.3.1 carry a grant, a floor and a throttle share. They still give durations and work, and nothing of
// the grant reaches the report (design §4.8.9).
func TestOldGrantLinesStillAggregate(t *testing.T) {
	old := func(durS int, grant float64) metrics.Line {
		return job("gamma", "e2e", durS, func(l *metrics.Line) {
			l.Mode, l.GrantCPU, l.WeightCPU, l.FloorCPU, l.CPUP90, l.CPUOverShare = "enforce", grant, 9, 2.25, 4.5, 0.8
			l.CPUMean, l.WorkCPU = 4, float64(durS)*4
		})
	}
	ls := []metrics.Line{old(60, 4.5), old(70, 4.5), old(30, 0), old(40, 0)}
	j := e2eOf(t, ls)
	if j.Runs != 4 || j.DurationP50S != 40 || j.WorkP50 != 160 {
		t.Errorf("%+v", j)
	}
	b, err := json.Marshal(Build(ls, t0.Add(-time.Hour), t0))
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"grant", "reduced", "ask", "floor", "unthrottled", "signals"} {
		if strings.Contains(strings.ToLower(string(b)), gone) {
			t.Errorf("the report still names %q: %s", gone, b)
		}
	}
	txt := Build(ls, t0.Add(-time.Hour), t0).Text()
	for _, gone := range []string{"grant", "reduced", "ask", "floor", "unthrottled", "signal"} {
		if strings.Contains(txt, gone) {
			t.Errorf("the text still names %q:\n%s", gone, txt)
		}
	}
}

// A native run or `idem lock` is still a run of the job, with its queue wait.
func TestNativeLinesAreRunsOfTheJob(t *testing.T) {
	ls := []metrics.Line{
		job("gamma", "e2e", 30, nil),
		job("gamma", "e2e", 300, func(l *metrics.Line) { l.Native, l.QueueMs = true, 4000 }),
	}
	if j := e2eOf(t, ls); j.Runs != 2 || j.QueueP90S != 4 {
		t.Errorf("%+v", j)
	}
}

// A run that no progress stopped is told apart from one Docker could not start.
func TestNoProgressRunIsCountedApart(t *testing.T) {
	run := func(stop string) metrics.Line {
		return metrics.Line{Kind: metrics.KindRun, Repo: "gamma", Run: "r", Mode: "enforce", Outcome: "not-tested", Stop: stop, At: t0}
	}
	rp := Build([]metrics.Line{run("no-progress"), run("")}, t0.Add(-time.Hour), t0).Repos[0]
	if rp.NotTestedBy[whyNoProgress] != 1 || rp.NotTestedBy[whyNoStart] != 1 {
		t.Errorf("%v", rp.NotTestedBy)
	}
}

// A run a hang stopped did only part of its work, even when the hang with the network off ended as a failure with no
// stop: it is left out of the median (design §4.8.9).
func TestHungRunsAreLeftOutOfTheWork(t *testing.T) {
	ls := []metrics.Line{
		job("gamma", "e2e", 400, func(l *metrics.Line) { l.WorkCPU = 1100 }),
		job("gamma", "e2e", 420, func(l *metrics.Line) { l.WorkCPU = 1200 }),
		job("gamma", "e2e", 100, func(l *metrics.Line) { l.WorkCPU, l.Hung, l.Outcome = 100, true, sched.OutcomeGate }),
		job("gamma", "e2e", 200, func(l *metrics.Line) { l.WorkCPU, l.Hung, l.Outcome = 200, true, sched.OutcomeGate }),
	}
	if w := e2eOf(t, ls).WorkP50; w != 1100 {
		t.Errorf("work per run %v, want 1100: the hung runs are left out", w)
	}
}

// A not-tested line's reason is read from the whole line: a hang first, then its stop, then idem's own failure, else
// a container that could not start.
func TestNotTestedReasonReadsTheWholeLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		l    metrics.Line
		want string
	}{
		{"hung, network on, no stop", metrics.Line{Hung: true}, whyNoProgress},
		{"hung with a stop", metrics.Line{Hung: true, Stop: "no-progress"}, whyNoProgress},
		{"timeout", metrics.Line{Stop: "timeout"}, whyTooSlow},
		{"run deadline", metrics.Line{Stop: "run-deadline"}, whyOutOfTime},
		{"interrupt", metrics.Line{Stop: "interrupt"}, whyInterrupted},
		{"idem failed", metrics.Line{IdemErr: true}, whyIdemError},
		{"nothing else", metrics.Line{}, whyNoStart},
	} {
		if got := notTestedWhy(tc.l); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	ls := []metrics.Line{
		job("gamma", "audit", 190, func(l *metrics.Line) { l.Hung, l.Net, l.Outcome = true, true, sched.OutcomeNotTested }),
		job("gamma", "audit", 5, func(l *metrics.Line) { l.IdemErr, l.Outcome = true, sched.OutcomeNotTested }),
	}
	by := e2eOfJob(t, ls, "audit").NotTestedBy
	if by[whyNoProgress] != 1 || by[whyIdemError] != 1 {
		t.Errorf("%v", by)
	}
}

func e2eOfJob(t *testing.T, ls []metrics.Line, name string) Job {
	t.Helper()
	for _, j := range Build(ls, t0.Add(-time.Hour), t0).Repos[0].Jobs {
		if j.Name == name {
			return j
		}
	}
	t.Fatal("no job ", name)
	return Job{}
}
