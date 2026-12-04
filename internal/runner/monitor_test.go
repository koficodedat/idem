package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/ui"
	"github.com/koficodedat/idem/internal/userconfig"
)

const nativeYAML = `version: 1
image: {ref: ghcr.io/o/r-ci}
jobs:
  lint:
    steps: [{run: "true"}]
  unit:
    steps: [{run: "true"}]
  e2e:
    needs: [unit]
    steps: [{run: "exit 3"}]
  report:
    needs: [e2e]
    steps: [{run: "true"}]
`

// Review focus 4: turning the scheduler on must not change what a run does, only record it.
func TestObserveDoesNotChangeARun(t *testing.T) {
	cfg, err := config.Parse([]byte(nativeYAML))
	if err != nil {
		t.Fatal(err)
	}
	repoDir := t.TempDir()
	run := func(mon *load.Monitor) *Result {
		t.Helper()
		res, err := Run(context.Background(), Options{
			Repo: &git.Repo{Dir: repoDir}, Config: cfg, Sha: "abc", Tree: "tree", Mode: plan.Full, Native: true, Parallel: 2,
			View: &ui.Plain{W: io.Discard}, RunID: "R", LockDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"), Monitor: mon,
			Alive: func(lock.Holder) bool { return true },
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	shape := func(r *Result) (ok bool, jobs []string, failed []string) {
		for _, j := range r.Jobs {
			state := "ok"
			if j.Skipped {
				state = "skipped"
			} else if !j.OK {
				state = "failed"
			}
			jobs = append(jobs, j.Name+":"+state)
		}
		return r.OK, jobs, r.Failed(cfg.JobOrder)
	}

	off := run(nil)
	dir := t.TempDir()
	mon := &load.Monitor{
		Mode: userconfig.Observe, Store: sched.Store{Dir: dir + "/sched"}, MetricsDir: dir + "/metrics",
		Repo: "r", Sha: "abc", RunID: "R", Poll: 10 * time.Millisecond,
		Take: func(context.Context) (sched.Sample, error) { return sched.Sample{}, nil },
	}
	on := run(mon)
	mon.Finish(load.RunEnd{OK: on.OK, Total: 4})

	ok1, jobs1, failed1 := shape(off)
	ok2, jobs2, failed2 := shape(on)
	if ok1 != ok2 || !reflect.DeepEqual(jobs1, jobs2) || !reflect.DeepEqual(failed1, failed2) {
		t.Errorf("scheduler changed the run:\n off: %v %v %v\n on:  %v %v %v", ok1, jobs1, failed1, ok2, jobs2, failed2)
	}
	if ok1 || len(failed1) != 1 || failed1[0] != "e2e" {
		t.Errorf("fixture is meant to fail e2e: %v %v", ok1, failed1)
	}

	// And the observed run left lines behind: one per job that started, and one for the run.
	ls, _ := metrics.Read(dir+"/metrics", time.Now().Add(-time.Hour))
	jobs, runs := 0, 0
	for _, l := range ls {
		switch l.Kind {
		case metrics.KindJob:
			jobs++
		case metrics.KindRun:
			runs++
		}
	}
	if jobs != 3 || runs != 1 { // report was skipped, so it never started
		t.Errorf("%d job lines and %d run lines: %+v", jobs, runs, ls)
	}
	if es, _ := os.ReadDir(dir + "/sched/leases"); len(es) != 0 {
		t.Errorf("leases left behind: %v", es)
	}
}

// roomFor returns a sample where the host has room for exactly n one-core jobs at the 85% ceiling.
func roomFor(n int) sched.Sample {
	cap := float64(n)/0.85 + 0.001
	return sched.Sample{HostCap: sched.Pool{CPU: cap, Mem: 64 << 30}, MemPressure: 2}
}

func enforceMon(t *testing.T, take func(context.Context) (sched.Sample, error), queue time.Duration) (*load.Monitor, string) {
	dir := t.TempDir()
	return &load.Monitor{
		Mode: userconfig.Enforce, Store: sched.Store{Dir: dir + "/sched", Sample: take, Spacing: time.Millisecond, PollMin: 5 * time.Millisecond, PollMax: 20 * time.Millisecond, Heartbeat: 20 * time.Millisecond},
		MetricsDir: dir + "/metrics", Repo: "r", Sha: "abc", RunID: "R", Poll: 10 * time.Millisecond, Take: take, Queue: queue,
		Ceiling: 0.85, Now: time.Now,
	}, dir
}

func runNative(t *testing.T, yaml string, mon *load.Monitor, parallel int) (*Result, error) {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return Run(context.Background(), Options{
		Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", Tree: "tree", Mode: plan.Full, Native: true, Parallel: parallel,
		View: &ui.Plain{W: io.Discard}, RunID: "R", LockDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"), Monitor: mon,
		Alive: func(lock.Holder) bool { return true },
	})
}

func TestEnforceRunsJobsOneAtATimeWhenOnlyOneFits(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
	mon, _ := enforceMon(t, take, 20*time.Second)
	yaml := "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n" +
		"  a: {steps: [{run: 'sleep 0.3'}]}\n  b: {steps: [{run: 'sleep 0.3'}]}\n  c: {steps: [{run: 'sleep 0.3'}]}\n"
	start := time.Now()
	res, err := runNative(t, yaml, mon, 3) // the runner would start all three at once
	if err != nil || !res.OK {
		t.Fatalf("%v %+v", err, res)
	}
	if took := time.Since(start); took < 850*time.Millisecond {
		t.Errorf("three 0.3 s jobs took %s: they overlapped although only one fits", took)
	}
	mon.Finish(load.RunEnd{OK: true})
}

func TestEnforceRefusesWhenTheMachineStaysBusy(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
	mon, _ := enforceMon(t, take, 300*time.Millisecond)
	// Another process's job holds the only slot for the whole test.
	h, err := mon.Store.Register(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef"}, sched.OnHost, sched.Pool{CPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	yaml := "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {steps: [{run: 'true'}]}}\n"
	res, err := runNative(t, yaml, mon, 2)
	var busy *load.BusyError
	if !errors.As(err, &busy) || !load.IsRefusal(err) {
		t.Fatalf("err = %v", err)
	}
	if res.OK || len(busy.Holders) != 1 || busy.Holders[0].Repo != "gamma" || !strings.Contains(err.Error(), "machine busy") {
		t.Errorf("%+v / %v", busy, err)
	}
	if es, _ := os.ReadDir(mon.Store.Dir + "/tickets"); len(es) != 0 {
		t.Errorf("tickets left: %v", es)
	}
	ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	if len(ls) != 1 || ls[0].Outcome != sched.OutcomeBusy || ls[0].QueueMs < 250 {
		t.Errorf("%+v", ls)
	}
}

func TestWaitingForRoomIsNotPartOfTheRunLimit(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
	mon, _ := enforceMon(t, take, 20*time.Second)
	h, _ := mon.Store.Register(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma"}, sched.OnHost, sched.Pool{CPU: 1})
	go func() { time.Sleep(700 * time.Millisecond); h.Release() }() // room appears after the whole run limit
	yaml := "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 500ms}\njobs: {a: {steps: [{run: 'sleep 0.1'}]}}\n"
	res, err := runNative(t, yaml, mon, 2)
	if err != nil || !res.OK {
		t.Fatalf("waited 0.7 s with a 0.5 s run limit and the run still counted the wait: %v %+v", err, res)
	}
}

func TestRunLimitStillAppliesOnceAdmitted(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
	mon, _ := enforceMon(t, take, 20*time.Second)
	yaml := "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 300ms}\njobs: {a: {steps: [{run: 'sleep 5'}]}}\n"
	res, err := runNative(t, yaml, mon, 2)
	if !errors.Is(err, ErrRunDeadline) || res.OK {
		t.Fatalf("err = %v, ok = %v", err, res.OK)
	}
}

// fakeExec fails the first step of a job with an out-of-memory kill n times, then succeeds.
type fakeExec struct {
	ooms int
	mu   sync.Mutex
	runs int
}

func (f *fakeExec) step(_ context.Context, _ *config.Job, _ int, _ config.Step, _ io.Writer) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs++
	if f.runs <= f.ooms {
		return 137, &oomError{limit: 1 << 30}
	}
	return 0, nil
}
func (f *fakeExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

func runOne(t *testing.T, mon *load.Monitor, ex executor) JobResult {
	t.Helper()
	cfg, _ := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {steps: [{run: 'x'}]}}\n"))
	o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
		View: &ui.Plain{W: io.Discard}, Monitor: mon, Native: true, Alive: func(lock.Holder) bool { return true }, abort: func(error) {}}
	return runJob(context.Background(), o, ex, cfg.Jobs["a"])
}

func TestMemoryKillRetriesOnceWithMoreMemory(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 5*time.Second)
	ex := &fakeExec{ooms: 1}
	r := runOne(t, mon, ex)
	if !r.OK || r.Fatal != nil || ex.runs != 2 {
		t.Fatalf("ok=%v fatal=%v runs=%d", r.OK, r.Fatal, ex.runs)
	}
	ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	var weights []int64
	var outcomes []string
	for _, l := range ls {
		if l.Kind == metrics.KindJob {
			weights = append(weights, l.WeightMem)
			outcomes = append(outcomes, l.Outcome)
		}
	}
	if len(weights) != 2 || weights[1] != weights[0]+weights[0]/2 || outcomes[0] != sched.OutcomeResource || outcomes[1] != sched.OutcomePass {
		t.Errorf("weights %v outcomes %v", weights, outcomes)
	}
}

func TestSecondMemoryKillEndsTheRunWithThePeaks(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 5*time.Second)
	ex := &fakeExec{ooms: 2}
	r := runOne(t, mon, ex)
	var re *load.ResourceError
	if r.OK || !errors.As(r.Fatal, &re) || re.Attempts != 2 || re.Job != "a" || !load.IsRefusal(r.Fatal) {
		t.Fatalf("ok=%v fatal=%v", r.OK, r.Fatal)
	}
	if ex.runs != 2 {
		t.Errorf("ran %d times, want exactly 2 (no third try)", ex.runs)
	}
}

func TestObserveDoesNotRetryAMemoryKill(t *testing.T) {
	mon := &load.Monitor{Mode: userconfig.Observe, Store: sched.Store{Dir: t.TempDir()}, MetricsDir: t.TempDir(), Repo: "r", RunID: "R"}
	ex := &fakeExec{ooms: 1}
	r := runOne(t, mon, ex)
	if r.OK || !r.Resource || ex.runs != 1 || r.Fatal != nil {
		t.Errorf("ok=%v resource=%v runs=%d fatal=%v", r.OK, r.Resource, ex.runs, r.Fatal)
	}
}

func TestIdemCPUsOnlyWhenEnforcing(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(8), nil }
	enf, _ := enforceMon(t, take, 5*time.Second)
	slot, err := enf.Enter(context.Background(), &config.Job{Name: "e2e", Weight: &config.Weight{CPU: 3.7, Mem: 1 << 30}}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Done(load.JobEnd{OK: true})
	if got := idemCPUs(enf, "e2e"); got != "3" {
		t.Errorf("IDEM_CPUS = %q, want 3 (whole cores)", got)
	}
	if got := idemCPUs(enf, "unknown"); got != "" {
		t.Errorf("a job with no slot: %q", got)
	}
	obs := &load.Monitor{Mode: userconfig.Observe, Store: sched.Store{Dir: t.TempDir()}, MetricsDir: t.TempDir(), Repo: "r", RunID: "R"}
	s2, _ := obs.Enter(context.Background(), &config.Job{Name: "e2e", Weight: &config.Weight{CPU: 3, Mem: 1 << 30}}, true, nil)
	defer s2.Done(load.JobEnd{OK: true})
	if got := idemCPUs(obs, "e2e"); got != "" {
		t.Errorf("observe must not change what a job sees: %q", got)
	}
	if got := idemCPUs(nil, "e2e"); got != "" {
		t.Errorf("nil monitor: %q", got)
	}
}

func TestEnforceRefusesWhenAnExclusiveLockStaysHeld(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 300*time.Millisecond)
	cfg, err := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {e2e: {exclusive: e2e, steps: [{run: 'true'}]}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	locks := t.TempDir()
	alive := func(lock.Holder) bool { return true }
	rel, err := lock.Acquire(context.Background(), locks, "e2e", lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma"}, alive, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	start := time.Now()
	res, err := Run(context.Background(), Options{
		Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", Tree: "tree", Mode: plan.Full, Native: true, Parallel: 1,
		View: &ui.Plain{W: io.Discard}, RunID: "R", LockDir: locks, LogDir: filepath.Join(t.TempDir(), "logs"), Monitor: mon, Alive: alive,
	})
	if !load.IsRefusal(err) || res.OK {
		t.Fatalf("a lock held past limits.queue is a refusal (exit 3): %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("waited %s", time.Since(start))
	}
}
