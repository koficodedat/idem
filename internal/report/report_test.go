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
	if err != nil || !strings.Contains(string(b), `"version":1`) || !strings.Contains(string(b), `"repos":[]`) {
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

// enforceJob is an enforce-mode job line with a grant, ask and duration.
func enforceJob(durS int, grant, ask float64, mod func(*metrics.Line)) metrics.Line {
	return job("gamma", "e2e", durS, func(l *metrics.Line) {
		l.Mode = "enforce"
		l.GrantCPU, l.WeightCPU = grant, ask
		if mod != nil {
			mod(l)
		}
	})
}

// grantLines is n reduced, mostly throttled runs (grant 4.5 of 9, redS seconds) and m unthrottled ones (30 s).
func grantLines(n int, redS int, m int) []metrics.Line {
	var ls []metrics.Line
	for i := 0; i < n; i++ {
		ls = append(ls, enforceJob(redS, 4.5, 9, func(l *metrics.Line) { l.CPUP90, l.CPUOverShare = 4.5, 0.8 })) // throttled
	}
	for i := 0; i < m; i++ {
		ls = append(ls, enforceJob(30, 0, 9, nil))
	}
	return ls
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

func hasSignal(j Job, sub string) bool {
	for _, s := range j.Signals {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestReducedGrantFigures(t *testing.T) {
	j := e2eOf(t, grantLines(10, 70, 10))
	if j.ReducedGrantRuns != 10 || j.GrantToAskMedian != 0.5 || j.ReducedP50S != 70 || j.UnthrottledP50S != 30 {
		t.Errorf("%+v", j)
	}
	if !hasSignal(j, "floor too low for this job: raise 25% to 50%") || len(j.Signals) != 1 {
		t.Errorf("signals %q", j.Signals)
	}
}

func TestAskLargerSignalAndTheTenRunMinimum(t *testing.T) {
	j := e2eOf(t, grantLines(10, 36, 10)) // 36 s is exactly 1.2 x 30 s
	if !hasSignal(j, "ask larger than needed: lower the 1.25 step or pin a smaller weight") || len(j.Signals) != 1 {
		t.Errorf("signals %q", j.Signals)
	}
	if j = e2eOf(t, grantLines(9, 70, 10)); len(j.Signals) != 0 || j.ReducedGrantRuns != 9 {
		t.Errorf("9 reduced runs: %+v", j)
	}
	if j = e2eOf(t, grantLines(10, 70, 9)); len(j.Signals) != 0 {
		t.Errorf("9 unthrottled runs: %q", j.Signals)
	}
	if j = e2eOf(t, grantLines(10, 45, 10)); len(j.Signals) != 0 { // between 1.25x and 2x: nothing to tune
		t.Errorf("middle: %q", j.Signals)
	}
}

func TestGrantFiguresUseEnforceLinesOnly(t *testing.T) {
	ls := grantLines(10, 70, 10)
	for i := 0; i < 10; i++ { // observe lines carry a grant too (the one enforce would give) but nothing was capped
		ls = append(ls, enforceJob(500, 4.5, 9, func(l *metrics.Line) { l.Mode = "observe" }))
	}
	j := e2eOf(t, ls)
	if j.ReducedGrantRuns != 10 || j.ReducedP50S != 70 || j.UnthrottledP50S != 30 || j.AskRows != (AskRows{Uncapped: 10, Mostly: 10}) {
		t.Errorf("%+v", j)
	}
}

// A native run or `idem lock` never has a grant, so its lines say nothing about one: they are left out of the
// reduced against unthrottled comparison, and long native runs of the same job do not trip a signal. They are still
// runs of the job, with their queue waits, and still a row of the learned-ask table (they feed the ask, §4.8.7).
func TestNativeLinesStayOutOfTheGrantComparison(t *testing.T) {
	ls := grantLines(10, 70, 0)
	for i := 0; i < 10; i++ {
		ls = append(ls, enforceJob(300, 0, 9, func(l *metrics.Line) { l.Native, l.QueueMs = true, 4000 }))
	}
	j := e2eOf(t, ls)
	if len(j.Signals) != 0 || j.UnthrottledP50S != 0 || j.ReducedGrantRuns != 10 {
		t.Errorf("native lines counted as unthrottled runs: signals %q, unthrottled p50 %v", j.Signals, j.UnthrottledP50S)
	}
	if j.Runs != 20 || j.QueueP90S != 4 || j.AskRows != (AskRows{Uncapped: 10, Mostly: 10}) {
		t.Errorf("native lines are still runs: %+v", j)
	}
	// Short native runs do not trip the other signal either.
	ls = grantLines(10, 70, 0)
	for i := 0; i < 10; i++ {
		ls = append(ls, enforceJob(10, 0, 9, func(l *metrics.Line) { l.Native = true }))
	}
	if j := e2eOf(t, ls); len(j.Signals) != 0 {
		t.Errorf("short native lines: signals %q", j.Signals)
	}
}

func TestAskRowsCountEachRowOfTheLearnedAskTable(t *testing.T) {
	ls := []metrics.Line{
		enforceJob(30, 0, 9, nil),                                      // no CPU limit
		enforceJob(30, 4.5, 9, func(l *metrics.Line) { l.CPUP90 = 2 }), // not throttled
		enforceJob(30, 4.5, 9, func(l *metrics.Line) { l.CPUP90 = 4.4 }),
		enforceJob(30, 4.5, 9, func(l *metrics.Line) { l.CPUP90 = 4.5; l.CPUOverShare = 0.6 }),
		enforceJob(30, 4.5, 9, func(l *metrics.Line) { l.CPUP90 = 4.5; l.CPUOverShare = 0.9 }),
	}
	j := e2eOf(t, ls)
	if j.AskRows.Uncapped != 2 || j.AskRows.Throttled != 1 || j.AskRows.Mostly != 2 {
		t.Errorf("%+v", j.AskRows)
	}
}

// A new line with a p90 of 0 and some CPU (a mean) keeps its p90; only a line from before the p90 falls back to the
// peak.
func TestZeroP90OfANewLineIsNotReplacedByThePeak(t *testing.T) {
	ls := []metrics.Line{enforceJob(30, 4.5, 9, func(l *metrics.Line) { l.PeakCPU, l.CPUMean, l.CPUP90 = 9, 0.05, 0 })}
	if j := e2eOf(t, ls); j.AskRows.Uncapped != 1 || j.AskRows.Throttled+j.AskRows.Mostly != 0 {
		t.Errorf("%+v", j.AskRows)
	}
}

func TestMachineBusyRateAndOtherBelowFloor(t *testing.T) {
	busy := func(below bool) metrics.Line {
		return enforceJob(0, 0, 9, func(l *metrics.Line) { l.Outcome = "machine-busy"; l.QueueMs = 900000; l.OtherBelowFloor = below })
	}
	ls := []metrics.Line{busy(true), busy(false), busy(true), enforceJob(30, 0, 9, nil)}
	run := func(out string) metrics.Line {
		return metrics.Line{V: 1, At: t0, Kind: metrics.KindRun, Repo: "gamma", Outcome: out}
	}
	ls = append(ls, run("machine-busy"), run("pass"), run("load-affected"), run("cancelled-deadline"))
	rp := Build(ls, t0.Add(-time.Hour), t0).Repos[0]
	if rp.MachineBusyRate != 0.25 || rp.OtherBelowFloorBusy != 2 {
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
	if j.ReducedGrantRuns != 0 || j.AskRows != (AskRows{}) {
		t.Errorf("%+v", j)
	}
}

func TestTextShowsReducedColumnAndSignals(t *testing.T) {
	txt := Build(grantLines(10, 70, 10), t0.Add(-time.Hour), t0).Text()
	for _, want := range []string{"reduced", "floor too low for this job: raise 25% to 50%", "gamma e2e"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
}

func TestAReducedRunThatWasNotThrottledIsAlsoUnthrottled(t *testing.T) {
	var ls []metrics.Line
	for i := 0; i < 10; i++ { // reduced grant, but the job never used it up
		ls = append(ls, enforceJob(30, 4.5, 9, func(l *metrics.Line) { l.CPUP90 = 2 }))
	}
	j := e2eOf(t, ls)
	if j.ReducedGrantRuns != 10 || j.UnthrottledP50S != 30 || j.AskRows.Uncapped != 10 {
		t.Errorf("%+v", j)
	}
}

// A job line for a job the run stopped before it started, or that a queue limit cancelled, is not a run of the
// job: it has no duration to compare, no grant to learn from and no peak.
func TestNotStartedAndCancelledJobLinesAreLeftOutOfTheFigures(t *testing.T) {
	ls := grantLines(10, 70, 10)
	for i := 0; i < 4; i++ { // would pull ReducedP50S down to 5 s and the unthrottled count up if counted
		ls = append(ls, enforceJob(5, 4.5, 9, func(l *metrics.Line) { l.NotStarted = true; l.PeakCPU = 9 }))
		ls = append(ls, enforceJob(0, 4.5, 9, func(l *metrics.Line) { l.Cancelled = true; l.PeakMem = 1 << 30 }))
	}
	ls = append(ls, metrics.Line{V: 1, At: t0, Kind: metrics.KindRun, Repo: "gamma", Outcome: "gate", JobsNotStarted: 3})
	r := Build(ls, t0.Add(-time.Hour), t0)
	j := e2eOf(t, ls)
	if j.ReducedGrantRuns != 10 || j.ReducedP50S != 70 || j.AskRows != (AskRows{Uncapped: 10, Mostly: 10}) ||
		j.PeakCPUP90 != 0 || j.PeakMemP90 != 0 || j.DurationP50S != 30 {
		t.Errorf("%+v", j)
	}
	if rp := r.Repos[0]; rp.JobsNotStarted != 3 || rp.JobsCancelled != 4 {
		t.Errorf("%+v", rp)
	}
}

func TestSignalBoundariesAreExact(t *testing.T) {
	lines := func(redS, untS int) []metrics.Line {
		var ls []metrics.Line
		for i := 0; i < 10; i++ {
			ls = append(ls, enforceJob(redS, 4.5, 9, func(l *metrics.Line) { l.CPUP90, l.CPUOverShare = 4.5, 0.8 }), enforceJob(untS, 0, 9, nil))
		}
		return ls
	}
	if j := e2eOf(t, lines(60, 30)); len(j.Signals) != 0 { // exactly 2x is not "more than 2x"
		t.Errorf("2x: %q", j.Signals)
	}
	if j := e2eOf(t, lines(50, 40)); !hasSignal(j, "ask larger") { // exactly 1.25x is "at most"
		t.Errorf("1.25x: %q", j.Signals)
	}
	if j := e2eOf(t, lines(51, 40)); len(j.Signals) != 0 { // just over 1.25x
		t.Errorf("over 1.25x: %q", j.Signals)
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

// Design §4.8.10 (superseded in 0.3.2): a reduced-grant run that timed out no longer points to a floor too low. A
// clock stop is not tested: it says how fast the machine was. The report still counts such runs; only durations
// signal.
func TestReducedRunTimeoutsAreCountedNotSignalled(t *testing.T) {
	ls := grantLines(10, 50, 10) // 50 s against 30 s: between 1.25x and 2x, nothing to tune by duration
	ls[0].TimedOut = true
	if j := e2eOf(t, ls); len(j.Signals) != 0 || j.ReducedTimeouts != 1 {
		t.Errorf("%+v", j)
	}
	// An unthrottled run that timed out is not counted as a reduced one.
	ls = grantLines(10, 50, 10)
	ls[len(ls)-1].TimedOut = true
	if j := e2eOf(t, ls); len(j.Signals) != 0 || j.ReducedTimeouts != 0 {
		t.Errorf("%+v", j)
	}
}

// Design §4.8.9: the learned-ask rows are counted per job whether or not any run had a reduced grant.
func TestTextShowsAskRowsWithoutReducedRuns(t *testing.T) {
	txt := Build(grantLines(0, 0, 3), t0.Add(-time.Hour), t0).Text()
	if !strings.Contains(txt, "gamma e2e: ask rows 3/0/0") {
		t.Errorf("no ask rows in:\n%s", txt)
	}
}

// A job whose every run was reduced and throttled has no unthrottled p50: the line says "none", not "0 s".
func TestNoUnthrottledRunsReadsNone(t *testing.T) {
	txt := Build(grantLines(3, 70, 0), t0.Add(-time.Hour), t0).Text()
	if !strings.Contains(txt, "p50 70 s against none unthrottled") || strings.Contains(txt, "0 s unthrottled") {
		t.Errorf("text:\n%s", txt)
	}
	if txt := Build(grantLines(3, 70, 2), t0.Add(-time.Hour), t0).Text(); !strings.Contains(txt, "against 30 s unthrottled") {
		t.Errorf("text:\n%s", txt)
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
	if rp := r.Repos[0]; rp.NotTested != 2 || rp.NotTestedBy[whyTooSlow] != 2 {
		t.Errorf("%+v", rp)
	}
	if txt := r.Text(); !strings.Contains(txt, "· 2 not tested: too slow\n") {
		t.Errorf("text:\n%s", txt)
	}
	ls = append(ls, run("interrupt"), run(""))
	if txt := Build(ls, t0.Add(-time.Hour), t0).Text(); !strings.Contains(txt, "· 4 not tested: 2 too slow, 1 interrupted, 1 could not start\n") {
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
	if rp.NotTested != 3 || rp.NotTestedBy[whyTooSlow] != 2 || rp.NotTestedBy[whyInterrupted] != 1 {
		t.Errorf("not tested %d %v", rp.NotTested, rp.NotTestedBy)
	}
	if w := rp.Jobs[0].WorkP50; w != 1100 {
		t.Errorf("work per run %v, want 1100: the median of the two finished runs only", w)
	}
}
