package report

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/metrics"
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
		ls = append(ls, job("puhls", "e2e", i*100, func(l *metrics.Line) {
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
	ls = append(ls, job("puhls", "lint", 5, nil), job("trigger", "e2e", 50, nil))
	ls = append(ls,
		metrics.Line{V: 1, At: t0, Kind: metrics.KindRun, Repo: "puhls", Outcome: "cancelled-deadline", JobsPassed: 2, JobsTotal: 3},
		metrics.Line{V: 1, At: t0, Kind: metrics.KindRun, Repo: "puhls", Outcome: "pass"})

	r := Build(ls, t0.Add(-time.Hour), t0)
	if r.Version != Version || len(r.Repos) != 2 || r.Repos[0].Name != "puhls" || r.Repos[1].Name != "trigger" {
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
	r := Build([]metrics.Line{job("puhls", "e2e", 508, func(l *metrics.Line) { l.PeakMem = 6 << 30; l.PeakCPU = 3.5 })}, t0.Add(-time.Hour), t0)
	txt := r.Text()
	for _, want := range []string{"puhls", "e2e", "508", "6.0 GiB", "3.5"} {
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
