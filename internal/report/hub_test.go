package report

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/metrics"
)

// hubRun is a line of a run the hub decided: outcome, minutes from accepting it to the verdict, the wait it first
// showed in minutes (0 for none) and how often it was requeued.
func hubRun(repo, outcome string, verdictMin, etaMin float64, attempt int) metrics.Line {
	l := metrics.Line{
		V: 1, At: t0, Kind: metrics.KindHubRun, Repo: repo, Run: "r", Mode: "hub", Outcome: outcome, Class: "normal",
		DurMs: int64(verdictMin * 60000), ETAMs: int64(etaMin * 60000), Attempt: attempt,
	}
	if etaMin > 0 {
		l.ETAActualMs = l.DurMs // the wait was shown when the hub accepted the run
	}
	return l
}

// The wait is compared with the time from when it was shown. A run that waited 20 minutes before any wait was shown, and
// then took 10 against a predicted 10, was right.
func TestETAErrorCountsFromWhenTheWaitWasShown(t *testing.T) {
	l := hubRun("alpha", "pass", 30, 10, 0)
	l.ETAActualMs = (10 * time.Minute).Milliseconds()
	r := Build([]metrics.Line{l}, t0.Add(-time.Hour), t0.Add(time.Hour))
	if a := r.Hub.Repos[0]; a.ETARuns != 1 || a.ETAErrorP50 != 1 {
		t.Errorf("eta: runs %d p50 %v, want 1.0 (10m of a predicted 10m)", a.ETARuns, a.ETAErrorP50)
	}
	if a := r.Hub.Repos[0]; a.VerdictP50S != 1800 {
		t.Errorf("the verdict time still counts from the accept: %v", a.VerdictP50S)
	}
}

func TestNoHubLinesNoHubSection(t *testing.T) {
	r := Build([]metrics.Line{job("alpha", "unit", 30, nil)}, t0.Add(-time.Hour), t0.Add(time.Hour))
	if r.Hub != nil {
		t.Errorf("hub section %+v", r.Hub)
	}
	if strings.Contains(r.Text(), "hub") {
		t.Errorf("text mentions the hub:\n%s", r.Text())
	}
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), `"hub"`) {
		t.Errorf("json has a hub key: %s", raw)
	}
}

func TestHubSectionPerRepo(t *testing.T) {
	lines := []metrics.Line{
		hubRun("alpha", "pass", 10, 10, 0), hubRun("alpha", "pass", 20, 10, 0), hubRun("alpha", "failure", 30, 20, 1),
		hubRun("alpha", "superseded", 1, 0, 0), hubRun("alpha", "cancelled", 2, 0, 0), hubRun("alpha", "not-tested", 40, 0, 1),
		hubRun("alpha", "error", 3, 0, 0),
		hubRun("beta", "pass", 8, 0, 0), // no wait was shown for it
	}
	r := Build(lines, t0.Add(-time.Hour), t0.Add(time.Hour))
	if r.Hub == nil || len(r.Hub.Repos) != 2 {
		t.Fatalf("hub %+v", r.Hub)
	}
	a, b := r.Hub.Repos[0], r.Hub.Repos[1]
	if a.Name != "alpha" || a.Runs != 7 || a.Superseded != 1 || a.Cancelled != 1 || a.NotTested != 2 {
		t.Errorf("alpha counts: %+v", a)
	}
	// Time to verdict is over the runs that got one: pass and failure, 10, 20 and 30 minutes.
	if a.VerdictP50S != 1200 || a.VerdictP90S != 1800 {
		t.Errorf("alpha verdict p50 %v p90 %v", a.VerdictP50S, a.VerdictP90S)
	}
	if want := 2.0 / 7; a.RequeueRate < want-1e-9 || a.RequeueRate > want+1e-9 {
		t.Errorf("requeue rate %v, want %v", a.RequeueRate, want)
	}
	// Error is actual over predicted: 1.0, 2.0 and 1.5 (the failure took 30 minutes of 20 predicted).
	if a.ETARuns != 3 || a.ETAErrorP50 != 1.5 || a.ETAErrorP90 != 2.0 {
		t.Errorf("alpha eta: runs %d p50 %v p90 %v", a.ETARuns, a.ETAErrorP50, a.ETAErrorP90)
	}
	if b.Name != "beta" || b.ETARuns != 0 || b.ETAErrorP50 != 0 || b.VerdictP50S != 480 {
		t.Errorf("beta: %+v", b)
	}
}

// Runs that ended without a verdict say nothing about how good the estimate was.
func TestETAErrorLeavesOutRunsWithoutAVerdict(t *testing.T) {
	r := Build([]metrics.Line{hubRun("alpha", "superseded", 90, 10, 0), hubRun("alpha", "cancelled", 90, 10, 0)}, t0.Add(-time.Hour), t0.Add(time.Hour))
	if got := r.Hub.Repos[0].ETARuns; got != 0 {
		t.Errorf("%d eta runs", got)
	}
}

func TestHubSectionIsInTheText(t *testing.T) {
	lines := []metrics.Line{hubRun("alpha", "pass", 10, 10, 0), hubRun("alpha", "pass", 20, 10, 0), hubRun("alpha", "superseded", 1, 0, 0)}
	txt := Build(lines, t0.Add(-time.Hour), t0.Add(time.Hour)).Text()
	for _, want := range []string{"hub", "alpha", "3 runs", "verdict p50 10m", "p90 20m", "1 superseded", "eta error", "p50 1.00", "p90 2.00", "2 runs"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
	if strings.Contains(txt, "no measurements") {
		t.Errorf("a period with only hub lines has measurements:\n%s", txt)
	}
}

// The hub's lines do not count as runs of the repo's own figures.
func TestHubLinesDoNotChangeTheRepoFigures(t *testing.T) {
	jobs := []metrics.Line{job("alpha", "unit", 30, nil), {V: 1, At: t0, Kind: metrics.KindRun, Repo: "alpha", Run: "r", Outcome: "pass", DurMs: 31000}}
	base := Build(jobs, t0.Add(-time.Hour), t0.Add(time.Hour))
	with := Build(append(jobs, hubRun("alpha", "pass", 10, 10, 0)), t0.Add(-time.Hour), t0.Add(time.Hour))
	if len(base.Repos) != len(with.Repos) || base.Repos[0].RunCount != with.Repos[0].RunCount || base.Repos[0].Jobs[0].Runs != with.Repos[0].Jobs[0].Runs {
		t.Errorf("base %+v with %+v", base.Repos, with.Repos)
	}
}
