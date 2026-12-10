package policy

import (
	"fmt"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/metrics"
)

// jobLines makes n passed lines of one job of repo, each lasting dur, in the runs named run0, run1, ...
func jobLines(repo, job, lane string, n int, dur time.Duration) []metrics.Line {
	var out []metrics.Line
	for i := 0; i < n; i++ {
		out = append(out, metrics.Line{
			V: 1, Kind: metrics.KindJob, Repo: repo, Job: job, Lane: lane, Run: fmt.Sprintf("run%d", i),
			At: t0.Add(time.Duration(i) * time.Hour), Outcome: "pass", DurMs: dur.Milliseconds(),
		})
	}
	return out
}

func hist(ls ...[]metrics.Line) History {
	var all []metrics.Line
	for _, l := range ls {
		all = append(all, l...)
	}
	return NewHistory(all)
}

func named(name string) func(*api.Run) { return func(r *api.Run) { r.Repo.Name = name } }

func TestHistoryNeedsFivePassesForEveryJob(t *testing.T) {
	enough := hist(jobLines("alpha", "unit", "light", 5, 2*time.Minute), jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
	light, heavy, ok := enough.Work("alpha")
	if !ok || light != 2*time.Minute || heavy != 8*time.Minute {
		t.Errorf("work %v %v %v, want 2m 8m true", light, heavy, ok)
	}
	few := hist(jobLines("alpha", "unit", "light", 5, 2*time.Minute), jobLines("alpha", "e2e", "heavy", 4, 8*time.Minute))
	if _, _, ok := few.Work("alpha"); ok {
		t.Error("a job with 4 passed runs gave a wait")
	}
	if _, _, ok := enough.Work("beta"); ok {
		t.Error("a repo with no history gave a wait")
	}
}

func TestHistoryCountsOnlyPassedJobRuns(t *testing.T) {
	ls := jobLines("alpha", "e2e", "heavy", 4, 8*time.Minute)
	fail := jobLines("alpha", "e2e", "heavy", 3, time.Minute)
	for i := range fail {
		fail[i].Outcome = "gate"
	}
	ns := jobLines("alpha", "e2e", "heavy", 2, 0)
	for i := range ns {
		ns[i].NotStarted = true
	}
	native := jobLines("alpha", "e2e", "heavy", 2, time.Minute)
	for i := range native {
		native[i].Native = true
	}
	if _, _, ok := hist(ls, fail, ns, native).Work("alpha"); ok {
		t.Error("failed, not-started and native lines counted as passes")
	}
}

func TestHistoryMedianOfPassedDurations(t *testing.T) {
	var ls []metrics.Line
	for i, m := range []int{1, 2, 9, 10, 30} {
		l := jobLines("alpha", "e2e", "heavy", 1, time.Duration(m)*time.Minute)[0]
		l.Run = fmt.Sprintf("r%d", i)
		l.At = t0.Add(time.Duration(i) * time.Hour)
		ls = append(ls, l)
	}
	if _, heavy, ok := hist(ls).Work("alpha"); !ok || heavy != 9*time.Minute {
		t.Errorf("heavy %v %v, want the median 9m", heavy, ok)
	}
}

func queued(id string, n int, repoName string, opts ...func(*api.Run)) api.Run {
	return mk(id, n, append([]func(*api.Run){named(repoName)}, opts...)...)
}

func TestETAIsTheHeavyWorkAheadPlusOwnJobs(t *testing.T) {
	h := hist(
		jobLines("alpha", "unit", "light", 5, 2*time.Minute), jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute),
		jobLines("beta", "e2e", "heavy", 5, 5*time.Minute),
	)
	now := t0.Add(time.Hour)
	runs := []api.Run{queued("b1", 1, "beta"), queued("a1", 2, "alpha"), queued("b2", 3, "beta")}
	line := Line(runs, nil, Settings{Fair: true}, now)
	// a1 is behind b1 (beta's turn first: both never had one, b1 is older): 5m ahead, own 2m of light work overlaps the
	// wait, then its own 8m.
	if got, ok := ETA(runs, line, "a1", nil, h, now); !ok || got != 13*time.Minute {
		t.Errorf("a1 eta %v %v, want 13m", got, ok)
	}
	// b1 is first: nothing ahead.
	if got, ok := ETA(runs, line, "b1", nil, h, now); !ok || got != 5*time.Minute {
		t.Errorf("b1 eta %v %v, want 5m", got, ok)
	}
}

func TestETAOwnLightWorkCanBeTheLongerPart(t *testing.T) {
	h := hist(jobLines("alpha", "unit", "light", 5, 20*time.Minute), jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("a1", 1, "alpha")}
	if got, ok := ETA(runs, Line(runs, nil, Settings{Fair: true}, t0), "a1", nil, h, t0); !ok || got != 28*time.Minute {
		t.Errorf("eta %v %v, want 28m", got, ok)
	}
}

func TestETACountsWhatTheHolderHasLeft(t *testing.T) {
	h := hist(jobLines("alpha", "e2e", "heavy", 5, 10*time.Minute))
	runs := []api.Run{queued("a0", 0, "alpha", state(api.StateRunning)), queued("a1", 1, "alpha")}
	now := t0.Add(4 * time.Minute)
	hold := &Turn{RunID: "a0", Job: "e2e", Since: t0}
	line := Line(runs, nil, Settings{Fair: true}, now)
	if got, ok := ETA(runs, line, "a1", hold, h, now); !ok || got != 16*time.Minute {
		t.Errorf("eta %v %v, want 6m left of the holder + 10m", got, ok)
	}
	over := t0.Add(15 * time.Minute) // the holder has run past its median
	if got, ok := ETA(runs, line, "a1", hold, h, over); !ok || got != 10*time.Minute {
		t.Errorf("eta %v %v, want 10m (nothing left of the holder)", got, ok)
	}
}

func TestETAUnknownWhenAnyRunAheadHasNoHistory(t *testing.T) {
	h := hist(jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("g1", 1, "gamma"), queued("a1", 2, "alpha")}
	line := Line(runs, nil, Settings{Fair: true}, t0.Add(time.Hour))
	if _, ok := ETA(runs, line, "a1", nil, h, t0.Add(time.Hour)); ok {
		t.Error("a wait was shown with a run of unknown length ahead")
	}
	if _, ok := ETA(runs, line, "g1", nil, h, t0.Add(time.Hour)); ok {
		t.Error("a wait was shown for a repo with no history")
	}
}

func TestETAReuseRunHasNone(t *testing.T) {
	h := hist(jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("a1", 1, "alpha", class(api.ClassReuse))}
	if _, ok := ETA(runs, Line(runs, nil, Settings{Fair: true}, t0), "a1", nil, h, t0); ok {
		t.Error("a reuse run got a wait")
	}
}

func TestETAWithNoHeavyJobIsItsOwnJobs(t *testing.T) {
	h := hist(jobLines("alpha", "unit", "light", 5, 3*time.Minute), jobLines("beta", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("b1", 1, "beta"), queued("a1", 2, "alpha")}
	line := Line(runs, nil, Settings{Fair: true}, t0)
	if got, ok := ETA(runs, line, "a1", nil, h, t0); !ok || got != 3*time.Minute {
		t.Errorf("eta %v %v, want 3m: light jobs never wait for the heavy lane", got, ok)
	}
}

func TestETAFollowsAnAttachedRunToItsHost(t *testing.T) {
	h := hist(jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("a1", 1, "alpha"), queued("a2", 2, "alpha", attached("a1"))}
	line := Line(runs, nil, Settings{Fair: true}, t0)
	if got, ok := ETA(runs, line, "a2", nil, h, t0); !ok || got != 8*time.Minute {
		t.Errorf("eta %v %v, want the host's 8m", got, ok)
	}
}

// The jobs of a repo are those of its biggest recent run, so a run that reused a pass (only live jobs) does not hide
// the heavy job.
func TestHistoryJobsComeFromTheBiggestRecentRun(t *testing.T) {
	ls := jobLines("alpha", "e2e", "heavy", 6, 8*time.Minute)
	ls = append(ls, jobLines("alpha", "unit", "light", 6, time.Minute)...)
	for i := range ls { // the newest run has only the unit job
		if ls[i].Job == "e2e" && ls[i].Run == "run5" {
			ls[i].Run = "old"
		}
	}
	if _, heavy, ok := hist(ls).Work("alpha"); !ok || heavy != 8*time.Minute {
		t.Errorf("heavy %v %v, want 8m", heavy, ok)
	}
}
