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
	if got, ok := etaAt(runs, line, "a1", nil, h, now); !ok || got != 13*time.Minute {
		t.Errorf("a1 eta %v %v, want 13m", got, ok)
	}
	// b1 is first: nothing ahead.
	if got, ok := etaAt(runs, line, "b1", nil, h, now); !ok || got != 5*time.Minute {
		t.Errorf("b1 eta %v %v, want 5m", got, ok)
	}
}

func TestETAOwnLightWorkCanBeTheLongerPart(t *testing.T) {
	h := hist(jobLines("alpha", "unit", "light", 5, 20*time.Minute), jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("a1", 1, "alpha")}
	if got, ok := etaAt(runs, Line(runs, nil, Settings{Fair: true}, t0), "a1", nil, h, t0); !ok || got != 28*time.Minute {
		t.Errorf("eta %v %v, want 28m", got, ok)
	}
}

func TestETACountsWhatTheHolderHasLeft(t *testing.T) {
	h := hist(jobLines("alpha", "e2e", "heavy", 5, 10*time.Minute))
	runs := []api.Run{queued("a0", 0, "alpha", state(api.StateRunning)), queued("a1", 1, "alpha")}
	now := t0.Add(4 * time.Minute)
	hold := &Turn{RunID: "a0", Job: "e2e", Since: t0}
	line := Line(runs, nil, Settings{Fair: true}, now)
	if got, ok := etaAt(runs, line, "a1", hold, h, now); !ok || got != 16*time.Minute {
		t.Errorf("eta %v %v, want 6m left of the holder + 10m", got, ok)
	}
	over := t0.Add(15 * time.Minute) // the holder has run past its median
	if got, ok := etaAt(runs, line, "a1", hold, h, over); !ok || got != 10*time.Minute {
		t.Errorf("eta %v %v, want 10m (nothing left of the holder)", got, ok)
	}
}

func TestETAUnknownWhenAnyRunAheadHasNoHistory(t *testing.T) {
	h := hist(jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("g1", 1, "gamma"), queued("a1", 2, "alpha")}
	line := Line(runs, nil, Settings{Fair: true}, t0.Add(time.Hour))
	if _, ok := etaAt(runs, line, "a1", nil, h, t0.Add(time.Hour)); ok {
		t.Error("a wait was shown with a run of unknown length ahead")
	}
	if _, ok := etaAt(runs, line, "g1", nil, h, t0.Add(time.Hour)); ok {
		t.Error("a wait was shown for a repo with no history")
	}
}

func TestETAReuseRunHasNone(t *testing.T) {
	h := hist(jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("a1", 1, "alpha", class(api.ClassReuse))}
	if _, ok := etaAt(runs, Line(runs, nil, Settings{Fair: true}, t0), "a1", nil, h, t0); ok {
		t.Error("a reuse run got a wait")
	}
}

func TestETAWithNoHeavyJobIsItsOwnJobs(t *testing.T) {
	h := hist(jobLines("alpha", "unit", "light", 5, 3*time.Minute), jobLines("beta", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("b1", 1, "beta"), queued("a1", 2, "alpha")}
	line := Line(runs, nil, Settings{Fair: true}, t0)
	if got, ok := etaAt(runs, line, "a1", nil, h, t0); !ok || got != 3*time.Minute {
		t.Errorf("eta %v %v, want 3m: light jobs never wait for the heavy lane", got, ok)
	}
}

func TestETAFollowsAnAttachedRunToItsHost(t *testing.T) {
	h := hist(jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
	runs := []api.Run{queued("a1", 1, "alpha"), queued("a2", 2, "alpha", attached("a1"))}
	line := Line(runs, nil, Settings{Fair: true}, t0)
	if got, ok := etaAt(runs, line, "a2", nil, h, t0); !ok || got != 8*time.Minute {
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

// etaAt is ETA with the default settings of the fair order, one lane holder at most.
func etaAt(runs, line []api.Run, id string, holder *Turn, h History, now time.Time) (time.Duration, bool) {
	var hs []Turn
	if holder != nil {
		hs = []Turn{*holder}
	}
	return ETA(runs, line, id, hs, Settings{Fair: true}, h, now)
}

func startedAt(at time.Time) func(*api.Run) { return func(r *api.Run) { r.Started = at } }

func alphaWork() History {
	return hist(jobLines("alpha", "unit", "light", 5, 2*time.Minute), jobLines("alpha", "e2e", "heavy", 5, 8*time.Minute))
}

// s1 is working in its light job and has not asked for the heavy lane yet; s2 arrives. s2 waits for s1's heavy job.
func TestETACountsAnActiveRunThatHasNotAskedForTheLaneYet(t *testing.T) {
	now := t0.Add(30 * time.Second)
	runs := []api.Run{
		queued("s1", 0, "alpha", state(api.StateRunning), startedAt(t0)),
		queued("s2", 30, "alpha"),
	}
	line := Line(runs, nil, Settings{Fair: true}, now)
	// s1 asks at 1m30s and holds the lane for 8m, to 9m30s. s2's light job is done at 2m; its heavy job runs 8m more.
	if got, ok := etaAt(runs, line, "s2", nil, alphaWork(), now); !ok || got != 17*time.Minute+30*time.Second {
		t.Errorf("eta %v %v, want 17m30s", got, ok)
	}
}

// Cap 1: the queued run cannot start until the working run is done, so its own light jobs come after that wait.
func TestETAWaitsForASlotWhenTheCapIsFull(t *testing.T) {
	h := hist(jobLines("alpha", "unit", "light", 5, 2*time.Minute), jobLines("alpha", "e2e", "heavy", 5, 10*time.Minute))
	runs := []api.Run{queued("a0", 0, "alpha", state(api.StateRunning)), queued("a1", 1, "alpha")}
	now := t0.Add(4 * time.Minute)
	hold := []Turn{{RunID: "a0", Job: "e2e", Since: t0}}
	set := Settings{Fair: true, Cap: 1}
	line := Line(runs, nil, set, now)
	// The holder has 6m left; then a1 starts, its light jobs take 2m, and its heavy job 10m.
	if got, ok := ETA(runs, line, "a1", hold, set, h, now); !ok || got != 18*time.Minute {
		t.Errorf("eta %v %v, want 6m + 2m + 10m", got, ok)
	}
}

// A run that already had its turn does not take another.
func TestETAIgnoresAnActiveRunThatIsPastItsHeavyJob(t *testing.T) {
	runs := []api.Run{
		queued("s1", 0, "alpha", state(api.StateRunning), startedAt(t0), func(r *api.Run) { r.HeavyAt = t0.Add(time.Minute) }),
		queued("s2", 30, "alpha"),
	}
	now := t0.Add(10 * time.Minute)
	if got, ok := etaAt(runs, Line(runs, nil, Settings{Fair: true}, now), "s2", nil, alphaWork(), now); !ok || got != 10*time.Minute {
		t.Errorf("eta %v %v, want 10m", got, ok)
	}
}

func TestETAUnknownWhenAnActiveRunHasNoHistory(t *testing.T) {
	runs := []api.Run{queued("g0", 0, "gamma", state(api.StateRunning)), queued("a1", 1, "alpha")}
	if _, ok := etaAt(runs, Line(runs, nil, Settings{Fair: true}, t0), "a1", nil, alphaWork(), t0); ok {
		t.Error("a wait was shown with an active run of unknown length ahead")
	}
}

// With a heavy lane of two, two holders are served at once and the third waiter takes the first free place.
func TestETAWithAWiderHeavyLane(t *testing.T) {
	h := hist(jobLines("alpha", "e2e", "heavy", 5, 10*time.Minute))
	runs := []api.Run{
		queued("a0", 0, "alpha", state(api.StateRunning)), queued("a1", 1, "alpha", state(api.StateRunning)),
		queued("a2", 2, "alpha"),
	}
	now := t0.Add(4 * time.Minute)
	hold := []Turn{{RunID: "a0", Job: "e2e", Since: t0}, {RunID: "a1", Job: "e2e", Since: t0.Add(2 * time.Minute)}}
	set := Settings{Fair: true, HeavyLane: 2}
	line := Line(runs, nil, set, now)
	// a0 is done in 6m; a2 then takes its place for 10m.
	if got, ok := ETA(runs, line, "a2", hold, set, h, now); !ok || got != 16*time.Minute {
		t.Errorf("eta %v %v, want 16m", got, ok)
	}
}
