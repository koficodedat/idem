package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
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

// Turning the scheduler on must not change what a run does, only record it.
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

// roomFor returns a sample where the host has room for exactly n jobs of the default 1 GiB memory ask at the 85%
// ceiling. Admission reads no CPU since 0.4.
func roomFor(n int) sched.Sample {
	mem := int64(float64(n)*(1<<30)/0.85) + 1<<20
	return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: mem}, VMCap: sched.Pool{CPU: 12, Mem: mem}, MemPressure: 2}
}

// oneJob is a lease's weight in roomFor's units: the default memory ask.
var oneJob = sched.Pool{CPU: 1, Mem: 1 << 30}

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
	h, err := mon.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef"}, sched.OnHost, sched.Light, oneJob.Mem, 0)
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

// Design §4.8.5: since 0.4 a wait for the machine counts against limits.run in enforce. Another repo holds the only
// room past the run's limit: the run ends at limits.run with the job not started, waiting for memory. Before 0.4 the
// enforce clock paused while the job waited, and the run went on until the room came.
func TestWaitingForRoomIsPartOfTheRunLimit(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
	mon, _ := enforceMon(t, take, 20*time.Second)
	defer mon.Finish(load.RunEnd{})
	h, err := mon.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma"}, sched.OnHost, sched.Light, oneJob.Mem, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release() // before TempDir's cleanup: the heartbeat writes until Release returns
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 500ms}\njobs: {a: {steps: [{run: x}]}}\n")
	o.Monitor = mon
	s := fakeSession(t, o, &countExec{})
	res, err := s.RunJobs(context.Background(), nil)
	if !errors.Is(err, ErrRunDeadline) || load.IsRefusal(err) || res == nil || res.OK {
		t.Fatalf("waited for room past a 0.5 s run limit: err %v", err)
	}
	if j := jobNamed(res, "a"); !j.NotStarted || !strings.HasPrefix(j.Waiting, "memory: ") {
		t.Errorf("a %+v: want not started, waiting for memory", j)
	}
}

// An idle machine in enforce, with the default poll interval and admissions spaced 100 ms apart: admission costs the
// spacing and little else, so a 1 s run starts both jobs and the deadline stops the one still working. Before, the
// loser of the race for the admit lock retried after 1 s and waited out the run: "b waited 1s and never started".
func TestAdmissionLeavesTheRunItsTime(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	dir := t.TempDir()
	mon := &load.Monitor{Mode: userconfig.Enforce, Store: sched.Store{Dir: dir + "/sched", Sample: take, Spacing: 100 * time.Millisecond,
		Heartbeat: 20 * time.Millisecond}, MetricsDir: dir + "/metrics", Repo: "r", Sha: "abc", RunID: "R", Poll: 10 * time.Millisecond,
		Take: take, Queue: 20 * time.Second, Ceiling: 0.85, Now: time.Now}
	defer mon.Finish(load.RunEnd{})
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 1s}\njobs:\n  a: {steps: [{run: x}]}\n  b: {steps: [{run: x}]}\n")
	o.Monitor = mon
	s := fakeSession(t, o, &blockExec{block: map[string]bool{"b": true}})
	res, err := s.RunJobs(context.Background(), nil)
	if !errors.Is(err, ErrRunDeadline) || res == nil {
		t.Fatalf("err %v", err)
	}
	order := []string{"a", "b"}
	if ns, sl := res.NotStarted(order), res.Slow(order); len(ns) != 0 || !reflect.DeepEqual(sl, []string{"b"}) || !jobNamed(res, "a").OK {
		t.Errorf("not started %v, stopped %v: want a passed and b stopped while it worked", ns, sl)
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
	return runOneWith(t, mon, ex, nil)
}

// runOneWith is runOne with the options changed by edit first (nil for none).
func runOneWith(t *testing.T, mon *load.Monitor, ex executor, edit func(*Options)) JobResult {
	t.Helper()
	cfg, _ := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {steps: [{run: 'x'}]}}\n"))
	o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
		View: &ui.Plain{W: io.Discard}, Monitor: mon, Native: true, Alive: func(lock.Holder) bool { return true }, abort: func(error) {}}
	if edit != nil {
		edit(&o)
	}
	return runJob(context.Background(), o, ex, cfg.Jobs["a"])
}

// seqExec answers the job's steps, attempt after attempt, from codes and errs in turn.
type seqExec struct {
	codes []int
	errs  []error
	runs  int
}

func (f *seqExec) step(context.Context, *config.Job, int, config.Step, io.Writer) (int, error) {
	i := min(f.runs, len(f.codes)-1)
	f.runs++
	return f.codes[i], f.errs[i]
}

func (f *seqExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

// In enforce one memory kill is never the verdict (design §4.8.6): when the retry's container then cannot start, the
// job is not tested, not a resource failure, and its reason keeps the kill.
func TestRetryThatCannotStartKeepsTheMemoryKill(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 5*time.Second)
	ex := &seqExec{codes: []int{137, 125}, errs: []error{&oomError{limit: 1 << 30}, &docker.StartError{Code: 125, Msg: "boom"}}}
	r := runOne(t, mon, ex)
	if ex.runs != 2 || r.Fatal != nil || r.Resource || !r.StartFailed || r.Failure() {
		t.Fatalf("runs %d %+v", ex.runs, r)
	}
	if !strings.HasPrefix(r.Reason, "killed: out of memory") || !strings.Contains(r.Reason, "docker could not start the container") {
		t.Errorf("reason %q", r.Reason)
	}
}

// A container that never started is not a failure of the session's: a later queue limit must not count it and turn
// the run into an ordinary failed run (design §4.8.5).
func TestStartFailureIsNotCountedAsFailing(t *testing.T) {
	var failing []string
	ex := &seqExec{codes: []int{125}, errs: []error{&docker.StartError{Code: 125, Msg: "boom"}}}
	r := runOneWith(t, nil, ex, func(o *Options) { o.failing = func(job string) { failing = append(failing, job) } })
	if !r.StartFailed || len(failing) != 0 {
		t.Errorf("job %+v counted as failing: %v", r, failing)
	}
}

// The job line of a container that never started carries the not-started mark, so the learned weight leaves it out.
func TestStartFailureMarksTheJobLineNotStarted(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 5*time.Second)
	ex := &seqExec{codes: []int{125}, errs: []error{&docker.StartError{Code: 125, Msg: "boom"}}}
	if r := runOne(t, mon, ex); !r.StartFailed {
		t.Fatalf("%+v", r)
	}
	ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	var marks []bool
	for _, l := range ls {
		if l.Kind == metrics.KindJob {
			marks = append(marks, l.NotStarted)
		}
	}
	if !reflect.DeepEqual(marks, []bool{true}) {
		t.Errorf("job lines' not-started marks %v, want [true]", marks)
	}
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

// waitView sends each wait the view is told of.
type waitView struct {
	ui.Plain
	waits chan string
}

func (v *waitView) Waiting(_, why string) {
	select {
	case v.waits <- why:
	default:
	}
}

// Design §4.8.3, "An exclusive lock and the heavy lane": a job takes its exclusive lock before its ticket. Another
// holder (an `idem lock e2e --heavy`) holds the lock and then asks for the heavy lane while this run's heavy job waits
// for the lock: the holder is admitted at once, finishes, and this job then runs. Were the ticket taken first, the job
// would hold the lane while waiting for the lock, and the holder would wait for the lane: a deadlock.
func TestLockBeforeTheLaneCannotDeadlock(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, dir := enforceMon(t, take, 5*time.Second)
	other := &load.Monitor{
		Mode: userconfig.Enforce, Store: sched.Store{Dir: dir + "/sched", Sample: take, Spacing: time.Millisecond, PollMin: 5 * time.Millisecond, PollMax: 20 * time.Millisecond, Heartbeat: 20 * time.Millisecond},
		MetricsDir: dir + "/metrics", Repo: "gamma", Sha: "def", RunID: "other", Poll: 10 * time.Millisecond, Take: take, Queue: 300 * time.Millisecond,
		Ceiling: 0.85, Now: time.Now,
	}
	cfg, err := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {e2e: {heavy: true, exclusive: e2e, steps: [{run: 'true'}]}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	locks := t.TempDir()
	alive := func(lock.Holder) bool { return true }
	rel, err := lock.Acquire(context.Background(), locks, "e2e", lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma"}, alive, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := &waitView{Plain: ui.Plain{W: io.Discard}, waits: make(chan string, 1)}
	type outcome struct {
		res *Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := Run(context.Background(), Options{
			Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", Tree: "tree", Mode: plan.Full, Native: true, Parallel: 1,
			View: v, RunID: "R", LockDir: locks, LogDir: filepath.Join(t.TempDir(), "logs"), Monitor: mon, Alive: alive,
		})
		done <- outcome{res, err}
	}()
	if why := <-v.waits; !strings.Contains(why, "e2e") {
		t.Fatalf("the job's first wait is %q, want the e2e lock", why)
	}
	// The job now waits for the lock. The holder asks for the heavy lane.
	slot, err := other.Enter(context.Background(), &config.Job{Name: "e2e", Heavy: &[]bool{true}[0]}, true, func(why string) {
		t.Errorf("the lock holder waited for the lane: %s", why)
	})
	if err != nil || slot == nil {
		rel()
		<-done
		t.Fatalf("the lock holder was not admitted: %v", err)
	}
	slot.Done(load.JobEnd{OK: true})
	rel()
	out := <-done
	if out.err != nil || !out.res.OK {
		t.Fatalf("the run after the holder: %v %+v", out.err, out.res)
	}
	mon.Finish(load.RunEnd{OK: true})
}

// Design §4.8.5: since 0.4 limits.run is wall time in enforce too, and a wait for an exclusive lock counts. Another
// repo holds the lock past the run's limit: the run ends at limits.run, not at limits.queue, and the job never
// started. No job failed, so the run is not tested, and the message says what the job waited for and who held it.
// Before 0.4 the enforce clock paused while every job waited, so the run waited out limits.queue and was refused as
// machine busy.
func TestEnforceClockCountsWaits(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 4*time.Second)
	defer mon.Finish(load.RunEnd{})
	res, err := runHeldLock(t, mon)
	if !errors.Is(err, ErrRunDeadline) || load.IsRefusal(err) || res == nil || res.OK {
		t.Fatalf("err = %v: want the run deadline, not a refusal", err)
	}
	order := []string{"e2e"}
	if ns := res.NotStarted(order); !reflect.DeepEqual(ns, order) {
		t.Errorf("not started %v", ns)
	}
	if j := jobNamed(res, "e2e"); j.Waiting != "the e2e lock, held by gamma e2e @ deadbee" || j.Failure() {
		t.Errorf("e2e %+v", j)
	}
	u := res.Untested(order)
	var se *SlowError
	if !errors.As(u, &se) || len(se.Jobs) != 0 || len(se.Waiting) != 1 || se.Waiting[0].Name != "e2e" || se.Stop() != StopRunDeadline {
		t.Fatalf("untested %#v", u)
	}
	msg := u.Error()
	if !strings.HasPrefix(msg, "not tested: out of push time (limits.run 200ms): e2e waited ") ||
		!strings.HasSuffix(msg, " for the e2e lock, held by gamma e2e @ deadbee, and never started") || strings.Contains(msg, "too slow") {
		t.Errorf("message %q", msg)
	}
	if se.HangHint() != "" {
		t.Errorf("a job that never started cannot be hung: %q", se.HangHint())
	}
}

// onWaitView calls on with each wait the view is told of, on the waiting job's goroutine.
type onWaitView struct {
	ui.Plain
	on func(why string)
}

func (v *onWaitView) Waiting(_, why string) { v.on(why) }

// A heavy job still waiting for the heavy lane when the run deadline falls never started; the message names the lane
// and its holder, as the live view did.
func TestHeavyLaneWaitAtTheDeadline(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 20*time.Second)
	defer mon.Finish(load.RunEnd{})
	h, err := mon.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef", Job: "e2e"},
		sched.OnHost, sched.Heavy, oneJob.Mem, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release() // before TempDir's cleanup: the heartbeat writes until Release returns
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {e2e: {heavy: true, steps: [{run: x}]}}\n")
	o.Monitor = mon
	var s *Session
	var once sync.Once
	o.View = &onWaitView{Plain: ui.Plain{W: io.Discard}, on: func(why string) {
		if strings.HasPrefix(why, sched.HeavyQueuedPrefix) {
			// The deadline falls while the job waits for the lane: the clock's own cancel, at a known moment.
			once.Do(func() { s.cancelRun(runDeadline{9 * time.Minute}) })
		}
	}}
	s = fakeSession(t, o, &countExec{})
	res, err := s.RunJobs(context.Background(), nil)
	if !errors.Is(err, ErrRunDeadline) || res == nil {
		t.Fatalf("err = %v", err)
	}
	if j := jobNamed(res, "e2e"); !j.NotStarted || j.Waiting != "the heavy lane behind gamma e2e @ deadbee" {
		t.Errorf("e2e %+v", j)
	}
	u := res.Untested([]string{"e2e"})
	if !IsSlow(u) || !strings.HasPrefix(u.Error(), "not tested: out of push time (limits.run 9m0s): e2e waited ") ||
		!strings.HasSuffix(u.Error(), " for the heavy lane behind gamma e2e @ deadbee, and never started") {
		t.Errorf("untested %v", u)
	}
}

// In every mode the clock starts when the session opens, so a lock wait counts. Nothing else bounds a lock wait in
// observe, and in enforce limits.queue is longer than limits.run here: a holder that never lets go must end the run
// at limits.run.
func TestClockStartsAtOpenInEveryMode(t *testing.T) {
	observe := &load.Monitor{Mode: userconfig.Observe, Store: sched.Store{Dir: t.TempDir()}, MetricsDir: t.TempDir(), Repo: "r", RunID: "R",
		Poll: 10 * time.Millisecond, Take: func(context.Context) (sched.Sample, error) { return sched.Sample{}, nil }}
	defer observe.Finish(load.RunEnd{})
	enforce, _ := enforceMon(t, func(context.Context) (sched.Sample, error) { return roomFor(4), nil }, 4*time.Second)
	defer enforce.Finish(load.RunEnd{})
	for name, mon := range map[string]*load.Monitor{"no monitor": nil, "mode off": {Mode: userconfig.Off}, "observe": observe, "enforce": enforce} {
		res, err := runHeldLock(t, mon)
		if !errors.Is(err, ErrRunDeadline) || load.IsRefusal(err) || res.OK {
			t.Errorf("%s: a lock held for good did not end the run at limits.run: err = %v", name, err)
		}
	}
}

// A post-deploy target has no run clock, and its own clock leaves lock waits out (design §4.9). In observe a lock
// held for good must still end the wait at limits.queue, as the same refusal enforce gives (exit 3), not hang. off
// is unchanged.
func TestTargetLockWaitIsBoundedByTheQueueInObserve(t *testing.T) {
	observe := &load.Monitor{Mode: userconfig.Observe, Store: sched.Store{Dir: t.TempDir()}, MetricsDir: t.TempDir(), Repo: "r", RunID: "R",
		Poll: 10 * time.Millisecond, Take: func(context.Context) (sched.Sample, error) { return sched.Sample{}, nil }, Queue: 100 * time.Millisecond}
	defer observe.Finish(load.RunEnd{})
	res, err := runHeldLockAs(t, observe, -1)
	if !load.IsRefusal(err) || res == nil || res.OK {
		t.Fatalf("a target's lock held past limits.queue in observe: err = %v, want the machine-busy refusal", err)
	}
	if j := res.Jobs[0]; !j.NotStarted || j.Fatal == nil {
		t.Errorf("the job never started and carries the refusal: %+v", j)
	}

	// An ordinary observe run is unchanged: its run clock from Open is what ends the wait.
	if _, err := runHeldLockAs(t, observe, 0); load.IsRefusal(err) || !errors.Is(err, ErrRunDeadline) {
		t.Errorf("an ordinary observe run: err = %v, want the run deadline", err)
	}
	// off is unchanged: nothing bounds the wait but the caller.
	if _, err := runHeldLockAs(t, &load.Monitor{Mode: userconfig.Off, Queue: 100 * time.Millisecond}, -1); load.IsRefusal(err) {
		t.Errorf("off must not refuse: %v", err)
	}
}

// runHeldLock runs one exclusive job with limits.run 200ms while another repo's e2e holds its lock until the test
// ends. The run itself is given at most 5 s, so a run with no clock fails instead of hanging.
func runHeldLock(t *testing.T, mon *load.Monitor) (*Result, error) {
	t.Helper()
	return runHeldLockAs(t, mon, 0)
}

// runHeldLockAs is runHeldLock with the given RunLimit (-1: a target's session), given at most 1 s when set.
func runHeldLockAs(t *testing.T, mon *load.Monitor, runLimit time.Duration) (*Result, error) {
	t.Helper()
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 200ms}\njobs: {e2e: {exclusive: e2e, steps: [{run: x}]}}\n")
	o.Monitor, o.RunLimit = mon, runLimit
	limit := 5 * time.Second
	if runLimit != 0 {
		limit = time.Second
		o.Pause = func() func() { return nil } // a target's clock: the wait is off it
	}
	holder := lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef", Job: "e2e"}
	rel, err := lock.Acquire(context.Background(), o.LockDir, "e2e", holder, o.Alive, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rel)
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	s := fakeSession(t, o, &countExec{})
	return s.RunJobs(ctx, nil)
}

// grantSample is a 12-core host and VM with other cores of other load on the host (ceiling 10.2 cores).
func grantSample(other float64) func(context.Context) (sched.Sample, error) {
	return func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, Host: sched.Pool{CPU: other, Mem: 8 << 30},
			VMCap: sched.Pool{CPU: 12, Mem: 16 << 30}, MemPressure: 2}, nil
	}
}

// enterContainer admits a container job with a declared weight, and leaves its slot until the test ends.
func enterContainer(t *testing.T, mon *load.Monitor, name string, cpu float64) {
	t.Helper()
	slot, err := mon.Enter(context.Background(), &config.Job{Name: name, Weight: &config.Weight{CPU: cpu, Mem: 1 << 30}}, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	t.Cleanup(func() { slot.Done(load.JobEnd{OK: true}) })
}

// Design §4.8.4: IDEM_CPUS is the cap less the other load, floored, whatever the job's CPU weight says; at least 1.
func TestIdemCPUsIsTheCapLessTheOtherLoad(t *testing.T) {
	big, _ := enforceMon(t, grantSample(5.9), 5*time.Second)
	enterContainer(t, big, "unit", 9)
	if got := idemCPUs(big, "unit", false); got != "4" {
		t.Errorf("cap 10 less 5.9 cores of other load: IDEM_CPUS = %q, want 4", got)
	}

	small, _ := enforceMon(t, func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 1, Mem: 32 << 30}, VMCap: sched.Pool{CPU: 1, Mem: 16 << 30}, MemPressure: 2}, nil
	}, 5*time.Second)
	enterContainer(t, small, "lint", 1)
	if got := idemCPUs(small, "lint", false); got != "1" {
		t.Errorf("a cap of 0.85: IDEM_CPUS = %q, want 1 (at least one)", got)
	}
}

// nativeIdemCPUs runs one native step and returns the IDEM_CPUS it saw, or "unset".
func nativeIdemCPUs(t *testing.T, mon *load.Monitor) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "cpus")
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {e2e: {weight: {cpu: 3.7, mem: 1g}, steps: [{run: 'printf %s \"${IDEM_CPUS-unset}\" > \"$OUT\"'}]}}\n")
	o.Monitor = mon
	o.Config.Jobs["e2e"].Env = map[string]string{"OUT": out}
	res, err := Run(context.Background(), o)
	if err != nil || !res.OK {
		t.Fatalf("%v %+v", err, res)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestIdemCPUsOnlyWhenEnforcing(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(8), nil }
	enf, _ := enforceMon(t, take, 5*time.Second)
	slot, err := enf.Enter(context.Background(), &config.Job{Name: "e2e", Weight: &config.Weight{CPU: 3.7, Mem: 1 << 30}}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Done(load.JobEnd{OK: true})
	if got := idemCPUs(enf, "e2e", true); got != "" {
		t.Errorf("a native job must never see IDEM_CPUS (design §4.8.7): %q", got)
	}
	if got := idemCPUs(enf, "unknown", false); got != "" {
		t.Errorf("a job with no slot: %q", got)
	}
	if got := idemCPUs(nil, "e2e", false); got != "" {
		t.Errorf("nil monitor: %q", got)
	}

	// The sample that sets IDEM_CPUS in enforce changes nothing a job sees in observe.
	obs := &load.Monitor{Mode: userconfig.Observe, Store: sched.Store{Dir: t.TempDir()}, MetricsDir: t.TempDir(), Repo: "r", RunID: "R",
		Poll: 10 * time.Millisecond, Take: grantSample(5.9), Now: time.Now}
	enterContainer(t, obs, "unit", 9)
	if got := idemCPUs(obs, "unit", false); got != "" {
		t.Errorf("observe must not change what a job sees: %q", got)
	}
	if cpus, shares, mem := obs.Limits("unit"); cpus != 0 || shares != 0 || mem != 0 {
		t.Errorf("observe limited the container: %v %d %d", cpus, shares, mem)
	}

	// And a native step itself, in enforce, gets none.
	enf2, _ := enforceMon(t, take, 5*time.Second)
	if got := nativeIdemCPUs(t, enf2); got != "unset" {
		t.Errorf("a native step saw IDEM_CPUS=%q in enforce", got)
	}
}

// noteView records the view's notes.
type noteView struct {
	ui.Plain
	mu    sync.Mutex
	notes []string
}

func (v *noteView) Note(line string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.notes = append(v.notes, line)
}

// Since 0.4 no job starts with less than it asked for (admission grants no CPU), so a job's start says nothing more,
// even under heavy other load.
func TestStartSaysNothingOfCPU(t *testing.T) {
	run := func(mon *load.Monitor) []string {
		t.Helper()
		cfg, _ := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {unit: {weight: {cpu: 9, mem: 1g}, steps: [{run: x}]}}\n"))
		v := &noteView{Plain: ui.Plain{W: io.Discard}}
		o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
			View: v, Monitor: mon, Alive: func(lock.Holder) bool { return true }, abort: func(error) {}}
		if r := runJob(context.Background(), o, &countExec{}, cfg.Jobs["unit"]); !r.OK {
			t.Fatalf("%+v", r)
		}
		return v.notes
	}
	enf, _ := enforceMon(t, grantSample(3.2), 5*time.Second)
	if notes := run(enf); len(notes) != 0 {
		t.Errorf("enforce: notes %q, want none", notes)
	}
	obs := &load.Monitor{Mode: userconfig.Observe, Store: sched.Store{Dir: t.TempDir()}, MetricsDir: t.TempDir(), Repo: "r", RunID: "R",
		Poll: 10 * time.Millisecond, Take: grantSample(3.2), Now: time.Now}
	if notes := run(obs); len(notes) != 0 {
		t.Errorf("observe says nothing a job would notice: %q", notes)
	}
}

// blockExec blocks the steps of the jobs in block until the run stops them; other jobs exit with fail[job] (0 when
// unset). It counts each job's steps.
type blockExec struct {
	block map[string]bool
	fail  map[string]int
	mu    sync.Mutex
	steps map[string]int
}

func (f *blockExec) step(ctx context.Context, job *config.Job, _ int, _ config.Step, _ io.Writer) (int, error) {
	f.mu.Lock()
	if f.steps == nil {
		f.steps = map[string]int{}
	}
	f.steps[job.Name]++
	f.mu.Unlock()
	if f.block[job.Name] {
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
	return f.fail[job.Name], nil
}

func (f *blockExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

func (f *blockExec) ran(job string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.steps[job]
}

func jobNamed(res *Result, name string) JobResult {
	for _, j := range append(append([]JobResult{}, res.Jobs...), res.Live...) {
		if j.Name == name {
			return j
		}
	}
	return JobResult{}
}

// Design §4.8.5, §7.1: the deadline stops the working job, which is not tested (stop run-deadline), not failed. The
// queued one never started. Neither is named in failed:.
func TestQueuedJobAtTheDeadlineIsNotStarted(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
	mon, _ := enforceMon(t, take, 20*time.Second)
	defer mon.Finish(load.RunEnd{})
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 300ms}\n"+
		"jobs:\n  a: {steps: [{run: x}]}\n  b: {steps: [{run: x}]}\n")
	o.Monitor = mon
	ex := &blockExec{block: map[string]bool{"a": true, "b": true}} // whichever gets the one slot works until stopped
	s := fakeSession(t, o, ex)
	res, err := s.RunJobs(context.Background(), nil)
	if !errors.Is(err, ErrRunDeadline) || res.OK {
		t.Fatalf("err = %v, ok = %v", err, res.OK)
	}
	order := o.Config.JobOrder
	slow, notStarted := res.Slow(order), res.NotStarted(order)
	if f := res.Failed(order); len(f) != 0 {
		t.Errorf("failed %v: a job the deadline stopped is not tested", f)
	}
	if len(slow) != 1 || len(notStarted) != 1 || slow[0] == notStarted[0] {
		t.Fatalf("stopped %v, not started %v: want one of each", slow, notStarted)
	}
	if c := res.Cancelled(order); len(c) != 0 {
		t.Errorf("cancelled %v: the deadline stops the working job, it does not cancel it", c)
	}
	if w := jobNamed(res, slow[0]); w.Stop != StopRunDeadline || !strings.Contains(w.Reason, "stopped at limits.run (300ms), not tested") || !strings.Contains(w.Reason, "not tested") {
		t.Errorf("working job %+v: want the deadline as its cause", w)
	}
	// Since 0.4 the wait counts and the message says what each job was doing: one worked, the other waited (for
	// memory, once its first note came).
	if u := res.Untested(order); !IsSlow(u) || !strings.HasPrefix(u.Error(), "not tested: out of push time (limits.run 300ms): "+slow[0]+" ran ") ||
		!strings.Contains(u.Error(), "; "+notStarted[0]+" waited ") || !strings.HasSuffix(u.Error(), " and never started") {
		t.Errorf("untested %v", u)
	}
	q := jobNamed(res, notStarted[0])
	if !q.NotTested || q.OK || ex.ran(q.Name) != 0 {
		t.Errorf("queued job %+v ran %d steps", q, ex.ran(q.Name))
	}
}

// roleExec gives each job a role by the order in which its first step starts: the first fails after start runs,
// the second works until the run stops it, any later one passes.
type roleExec struct {
	start func()
	mu    sync.Mutex
	order []string
}

func (f *roleExec) step(ctx context.Context, job *config.Job, _ int, _ config.Step, _ io.Writer) (int, error) {
	f.mu.Lock()
	f.order = append(f.order, job.Name)
	n := len(f.order)
	f.mu.Unlock()
	switch n {
	case 1:
		f.start()
		return 1, nil
	case 2:
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
	return 0, nil
}

func (f *roleExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

// Design §4.8.5: a job already failed when the queue limit ends a wait. The run is an ordinary failed run (exit 1),
// not machine-busy. The queued job is not started and the job still working is cancelled: neither is failed.
func TestBusyAfterAFailureIsAnOrdinaryFailure(t *testing.T) {
	// Memory for two jobs.
	take := func(context.Context) (sched.Sample, error) { return roomFor(2), nil }
	// Long enough for two admissions that race for the admit lock; the third job's own wait then runs it out.
	mon, _ := enforceMon(t, take, 2*time.Second)
	t.Cleanup(mon.Stop)
	// Two jobs start (two at a time); the third waits for one of them, then for the machine.
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n  a: {weight: {cpu: 4, mem: 1g}, steps: [{run: x}]}\n  b: {weight: {cpu: 4, mem: 1g}, steps: [{run: x}]}\n  c: {weight: {cpu: 4, mem: 1g}, steps: [{run: x}]}\n")
	o.Monitor = mon
	ex := &roleExec{start: func() {
		// Another repo takes the room the first job leaves, and keeps it.
		h, err := mon.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma"}, sched.OnHost, sched.Light, oneJob.Mem, 0)
		if err != nil {
			t.Error(err)
		} else {
			t.Cleanup(h.Release)
		}
	}}
	s := fakeSession(t, o, ex)
	s.o.Native = false // admitted as container jobs; the fake executor runs the steps
	res, err := s.RunJobs(context.Background(), nil)
	if !errors.Is(err, ErrQueueAfterFailure) || load.IsRefusal(err) {
		t.Fatalf("err = %v (refusal %v), want an ordinary failure", err, load.IsRefusal(err))
	}
	ex.mu.Lock()
	started := append([]string(nil), ex.order...)
	ex.mu.Unlock()
	if len(started) != 2 {
		t.Fatalf("started %v, want two jobs", started)
	}
	queued := "abc"
	for _, n := range started {
		queued = strings.ReplaceAll(queued, n, "")
	}
	if !strings.HasPrefix(err.Error(), "1 job(s) failed; "+queued+" never started: machine busy") {
		t.Errorf("message %q", err.Error())
	}
	// A run that failed on its code gets no advice to push again, and the footer's own "; ..." joins cleanly.
	if strings.Contains(err.Error(), "Push again") || strings.HasSuffix(err.Error(), ".") {
		t.Errorf("message %q: no advice, no trailing period", err.Error())
	}
	order := o.Config.JobOrder
	if f, ns, c := res.Failed(order), res.NotStarted(order), res.Cancelled(order); !reflect.DeepEqual(f, started[:1]) ||
		!reflect.DeepEqual(ns, []string{queued}) || !reflect.DeepEqual(c, started[1:]) {
		t.Errorf("failed %v, not started %v, cancelled %v (started %v)", f, ns, c, started)
	}
	if q := jobNamed(res, queued); !q.NotTested || q.Fatal != nil {
		t.Errorf("%+v: not started, and no fatal refusal", q)
	}
	// The job lines say so too, and the run is a gate failure, not load-affected.
	if out := mon.Finish(load.RunEnd{OK: false, Total: 3, NotStarted: 1}); out != sched.OutcomeGate {
		t.Errorf("run outcome %q, want gate", out)
	}
	ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	for _, l := range ls {
		if l.Kind != metrics.KindJob {
			continue
		}
		cancelled := l.Job == started[1]
		if l.Cancelled != cancelled || l.NotStarted {
			t.Errorf("job %s line: cancelled %v, notStarted %v (cancelled job is %s)", l.Job, l.Cancelled, l.NotStarted, started[1])
		}
	}
}

// Machine-busy is unchanged when no job failed: a job still working when another's queue runs out is stopped, and
// the run is refused.
func TestBusyWhileAnotherJobStillWorksIsMachineBusy(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
	mon, _ := enforceMon(t, take, 300*time.Millisecond)
	defer mon.Finish(load.RunEnd{})
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n  a: {steps: [{run: x}]}\n  b: {steps: [{run: x}]}\n")
	o.Monitor = mon
	ex := &blockExec{block: map[string]bool{"a": true, "b": true}}
	s := fakeSession(t, o, ex)
	start := time.Now()
	res, err := s.RunJobs(context.Background(), nil)
	if !load.IsRefusal(err) || errors.Is(err, ErrQueueAfterFailure) {
		t.Fatalf("err = %v, want machine busy", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the working job was not stopped: the run took %s", took)
	}
	order := o.Config.JobOrder
	// Nothing is recorded for a refused run; the stopped job is not "cancelled", which is only for the queue limit
	// after a failure. Since 0.4 it is not failed either: idem stopped it, so it has no exit of its own and is not
	// tested (sched.Judge).
	f, ns := res.Failed(order), res.NotStarted(order)
	if len(f) != 0 || len(ns) != 1 || len(res.Cancelled(order)) != 0 {
		t.Fatalf("failed %v, not started %v, cancelled %v", f, ns, res.Cancelled(order))
	}
	stoppedJob := map[string]string{"a": "b", "b": "a"}[ns[0]]
	if j := jobNamed(res, stoppedJob); j.OK || j.Exit != nil || j.Verdict() != sched.VerdictNotTested {
		t.Errorf("stopped job %+v: want no exit, not tested", j)
	}
	// The stopped job's metrics line is marked, so it is not a short run of the job (it is no gate or load-affected
	// run either).
	ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	n := 0
	for _, l := range ls {
		if l.Kind == metrics.KindJob && l.Job == stoppedJob {
			n++
			if !l.Cancelled || l.NotStarted || l.Outcome != sched.OutcomeNotTested {
				t.Errorf("job %s line: cancelled %v, notStarted %v, outcome %s, want a cancelled mark, not tested", l.Job, l.Cancelled, l.NotStarted, l.Outcome)
			}
		}
	}
	if n != 1 {
		t.Errorf("%d lines for the stopped job %s: %+v", n, stoppedJob, ls)
	}
}

// A later phase after the run ended never starts: it never enters the queue and its step never runs.
func TestJobsAfterTheRunEndedNeverStart(t *testing.T) {
	yaml := "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 300ms}\n" +
		"jobs:\n  a: {steps: [{run: x}]}\n  c: {steps: [{run: x}]}\n  b: {needs: [c], steps: [{run: x}]}\n"
	observe := func(t *testing.T) *load.Monitor {
		return &load.Monitor{Mode: userconfig.Observe, Store: sched.Store{Dir: t.TempDir()}, MetricsDir: t.TempDir(), Repo: "r", RunID: "R",
			Poll: 10 * time.Millisecond, Take: func(context.Context) (sched.Sample, error) { return roomFor(4), nil }}
	}
	enforce := func(t *testing.T) *load.Monitor {
		m, _ := enforceMon(t, func(context.Context) (sched.Sample, error) { return roomFor(4), nil }, 20*time.Second)
		return m
	}
	for name, mk := range map[string]func(*testing.T) *load.Monitor{"observe": observe, "enforce": enforce} {
		t.Run(name, func(t *testing.T) {
			mon := mk(t)
			o := sessionOptions(t, yaml)
			o.Monitor = mon
			ex := &blockExec{block: map[string]bool{"a": true}}
			s := fakeSession(t, o, ex)
			res, err := s.RunJobs(context.Background(), nil)
			mon.Finish(load.RunEnd{})
			if !errors.Is(err, ErrRunDeadline) {
				t.Fatalf("err = %v", err)
			}
			order := o.Config.JobOrder
			// a and c are admitted one after the other. Since 0.4 the wait for admission is on the clock in enforce too,
			// and the loser of the race for the admit lock may wait out the deadline: then a, or c, is not started too,
			// and a is not stopped. b, in the next phase, never starts either way.
			ns, f, sl := res.NotStarted(order), res.Failed(order), res.Slow(order)
			aDone := reflect.DeepEqual(sl, []string{"a"}) || (len(sl) == 0 && slices.Contains(ns, "a"))
			if !slices.Contains(ns, "b") || len(f) != 0 || !aDone || len(res.Cancelled(order)) != 0 {
				t.Errorf("not started %v, failed %v, stopped %v, cancelled %v", ns, f, sl, res.Cancelled(order))
			}
			if ex.ran("b") != 0 {
				t.Errorf("b's step ran after the run ended")
			}
			ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
			for _, l := range ls {
				if l.Job == "b" {
					t.Errorf("b took a lease after the run ended: %+v", l)
				}
			}
		})
	}
}

// A job admitted just as the run deadline fell (the session's run has ended, and the job's context has not heard
// yet) never starts: it is not started, not cancelled after starting, and its step never runs.
func TestJobAdmittedAfterTheRunEndedIsNotStarted(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 5*time.Second)
	t.Cleanup(mon.Stop)
	cfg, _ := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {steps: [{run: x}]}}\n"))
	o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
		View: &ui.Plain{W: io.Discard}, Monitor: mon, Native: true, Alive: func(lock.Holder) bool { return true }, abort: func(error) {},
		ended: func() bool { return true }, cause: func() error { return runDeadline{time.Hour} }}
	ex := &countExec{}
	r := runJob(context.Background(), o, ex, cfg.Jobs["a"])
	if !r.NotStarted || r.Cancelled || r.OK || !r.NotTested || !strings.Contains(r.Reason, "run exceeded 1h0m0s") {
		t.Errorf("%+v: want not started", r)
	}
	if ex.steps["a"] != 0 {
		t.Errorf("the step ran %d times after the run ended", ex.steps["a"])
	}
	// The job's line is marked, and the run is not load-affected by a job that never started.
	if out := mon.Finish(load.RunEnd{OK: false, Total: 1, NotStarted: 1}); out == sched.OutcomeLoadAffected {
		t.Errorf("run outcome %q", out)
	}
	var jobLines int
	ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	for _, l := range ls {
		if l.Kind == metrics.KindJob {
			jobLines++
			if l.Job != "a" || !l.NotStarted || l.Cancelled {
				t.Errorf("line %+v: want a not started, not cancelled", l)
			}
		}
	}
	if jobLines != 1 {
		t.Errorf("%d job lines, want 1", jobLines)
	}
}

// failingFinishExec fails the first job whose step runs, and holds that job's finish (copying artifacts, say) until
// the run ends; any other job passes.
type failingFinishExec struct {
	mu    sync.Mutex
	first string
}

func (f *failingFinishExec) step(_ context.Context, job *config.Job, _ int, _ config.Step, _ io.Writer) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.first == "" {
		f.first = job.Name
	}
	if f.first == job.Name {
		return 1, nil
	}
	return 0, nil
}

func (f *failingFinishExec) finish(ctx context.Context, job *config.Job, ok bool) (map[string]string, error) {
	if !ok {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	return nil, nil
}

// Design §4.8.5: a job that failed counts from the moment its steps fail, not from when idem has finished with it.
// The other job's queue limit runs out while the failed job still holds its lease (copying its artifacts): that is
// a failed run, not machine-busy, so the failure is recorded and posted.
func TestFailureStillFinishingCountsForTheQueueLimit(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
	mon, _ := enforceMon(t, take, 500*time.Millisecond)
	defer mon.Finish(load.RunEnd{})
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n  a: {steps: [{run: x}]}\n  b: {steps: [{run: x}]}\n")
	o.Monitor = mon
	ex := &failingFinishExec{}
	s := fakeSession(t, o, ex)
	res, err := s.RunJobs(context.Background(), nil)
	if !errors.Is(err, ErrQueueAfterFailure) || load.IsRefusal(err) {
		t.Fatalf("err = %v (refusal %v): the failure was dropped as machine-busy", err, load.IsRefusal(err))
	}
	ex.mu.Lock()
	first := ex.first
	ex.mu.Unlock()
	other := map[string]string{"a": "b", "b": "a"}[first]
	order := o.Config.JobOrder
	if f, ns := res.Failed(order), res.NotStarted(order); !reflect.DeepEqual(f, []string{first}) || !reflect.DeepEqual(ns, []string{other}) {
		t.Errorf("failed %v, not started %v", f, ns)
	}
}

// oomThenEndExec is killed for memory once, and the run ends while idem finishes with that attempt: the retry is
// still waiting for the machine when the run ends.
type oomThenEndExec struct{ end context.CancelCauseFunc }

func (f *oomThenEndExec) step(context.Context, *config.Job, int, config.Step, io.Writer) (int, error) {
	return 137, &oomError{limit: 1 << 30}
}

func (f *oomThenEndExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	f.end(errors.New("the run ended"))
	return nil, nil
}

// A memory-kill retry that the run's end keeps from starting is not a job that never started: it ran once and was
// killed, and says so.
func TestMemoryRetryCutShortIsNotNotStarted(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 5*time.Second)
	defer mon.Finish(load.RunEnd{})
	cfg, _ := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {steps: [{run: x}]}}\n"))
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
		View: &ui.Plain{W: io.Discard}, Monitor: mon, Native: true, Alive: func(lock.Holder) bool { return true }, abort: func(error) {}}
	r := runJob(ctx, o, &oomThenEndExec{end: cancel}, cfg.Jobs["a"])
	if r.NotStarted || r.OK || !strings.Contains(r.Reason, "out of memory") {
		t.Errorf("%+v: want the first attempt's memory kill, not a job that never started", r)
	}
	// In enforce one memory kill is never the verdict (design §4.8.6): the job is not tested.
	if r.Resource || r.Verdict() != sched.VerdictNotTested {
		t.Errorf("%+v: verdict %s, want not tested", r, r.Verdict())
	}
}

// killOnceExec is killed for memory on its first step and passes after that; killed says the kill happened.
type killOnceExec struct {
	killed atomic.Bool
}

func (f *killOnceExec) step(context.Context, *config.Job, int, config.Step, io.Writer) (int, error) {
	if f.killed.CompareAndSwap(false, true) {
		return 137, &oomError{limit: 1 << 30}
	}
	return 0, nil
}

func (f *killOnceExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

// In enforce a memory-killed job whose retry waits for memory until limits.run falls is not tested, not failed: one
// kill is never the verdict (design §4.8.6). The run exits 3, and the reason keeps the kill.
func TestRetryKeptFromStartingByTheDeadlineIsNotTested(t *testing.T) {
	res, err := retryKeptFromStarting(t, runDeadline{9 * time.Minute})
	if !errors.Is(err, ErrRunDeadline) {
		t.Fatalf("err = %v, want the run deadline", err)
	}
	j := jobNamed(res, "a")
	if f := res.Failed([]string{"a"}); len(f) != 0 {
		t.Errorf("failed %v: one memory kill in enforce was posted as a failure", f)
	}
	if j.Resource || j.NotStarted || j.Verdict() != sched.VerdictNotTested || j.StoppedBy != StopRunDeadline ||
		!strings.Contains(j.Reason, "out of memory") || !strings.Contains(j.Reason, "the retry never started") {
		t.Errorf("%+v: verdict %s, want not tested with the kill in its reason", j, j.Verdict())
	}
}

// retryKeptFromStarting runs job a in enforce: it is killed for memory once, its retry waits for memory, and the
// run ends with cause while it waits.
func retryKeptFromStarting(t *testing.T, cause error) (*Result, error) {
	t.Helper()
	ex := &killOnceExec{}
	take := func(context.Context) (sched.Sample, error) {
		s := roomFor(4)
		if ex.killed.Load() {
			s.MemPressure = sched.CriticalPressure // the retry waits for memory
		}
		return s, nil
	}
	mon, _ := enforceMon(t, take, 20*time.Second)
	t.Cleanup(func() { mon.Finish(load.RunEnd{}) })
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {steps: [{run: x}]}}\n")
	o.Monitor = mon
	var s *Session
	var once sync.Once
	o.View = &onWaitView{Plain: ui.Plain{W: io.Discard}, on: func(string) {
		if ex.killed.Load() {
			once.Do(func() { s.cancelRun(cause) })
		}
	}}
	s = fakeSession(t, o, ex)
	return s.RunJobs(context.Background(), nil)
}

// When a queue limit reached after another job's failure ends the run while a memory-killed job's retry waits, that
// job is cancelled (design §4.8.5): it is listed as such, never as failed or in no list at all.
func TestRetryKeptFromStartingByAQueueLimitIsCancelled(t *testing.T) {
	res, _ := retryKeptFromStarting(t, &queueAfterFailure{failed: 1, job: "b", busy: &load.BusyError{}})
	j := jobNamed(res, "a")
	order := []string{"a"}
	if c, f := res.Cancelled(order), res.Failed(order); len(c) != 1 || len(f) != 0 || j.Verdict() != sched.VerdictNotTested {
		t.Errorf("cancelled %v, failed %v, verdict %s: %+v", c, f, j.Verdict(), j)
	}
}

// pollFailExec fails every attempt of a polled script named wait-*, as a check does until the site is ready; jobs pass.
type pollFailExec struct{}

func (pollFailExec) step(_ context.Context, job *config.Job, _ int, _ config.Step, _ io.Writer) (int, error) {
	if strings.HasPrefix(job.Name, "wait") {
		return 1, nil
	}
	return 0, nil
}

func (pollFailExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

// A failed poll or run-step attempt is not a job of the run: it never turns a later machine-busy refusal (exit 3)
// into a failed run (design §4.8.5).
func TestFailedPollAttemptIsNotAFailedJob(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
	mon, _ := enforceMon(t, take, 150*time.Millisecond)
	defer mon.Finish(load.RunEnd{})
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n  a: {steps: [{run: x}]}\n")
	o.Monitor = mon
	s := fakeSession(t, o, pollFailExec{})
	if r := s.RunScriptPoll(context.Background(), "wait", "check"); r.OK {
		t.Fatalf("fixture: the poll attempt passed: %+v", r)
	}
	if r := s.RunScript(context.Background(), "wait-run", "check"); r.OK {
		t.Fatalf("fixture: the run step passed: %+v", r)
	}
	if n := s.failures(); n != 0 {
		t.Errorf("failures() = %d after failed script attempts, want 0", n)
	}
	h, err := mon.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma"}, sched.OnHost, sched.Light, 2<<30, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if _, err := s.RunJobs(context.Background(), nil); !load.IsRefusal(err) || errors.Is(err, ErrQueueAfterFailure) {
		t.Errorf("err = %v: a failed poll attempt turned machine-busy into a failed run", err)
	}
}

// The live view marks a job the run stopped as stopped, not failed, and gives it no log tail.
func TestViewJobMarksStoppedJobs(t *testing.T) {
	for _, r := range []JobResult{{Name: "a", NotStarted: true, Reason: "run stopped"}, {Name: "a", Cancelled: true, Reason: "run stopped"}} {
		if j := viewJob(r, []string{"noise"}); !j.Stopped || j.LogTail != nil || j.LogPath != "" {
			t.Errorf("%+v: %+v", r, j)
		}
	}
	if j := viewJob(JobResult{Name: "a", Reason: "exit code 1", LogPath: "/x"}, []string{"boom"}); j.Stopped || len(j.LogTail) != 1 || j.LogPath != "/x" {
		t.Errorf("a failed job: %+v", j)
	}
}

// finishFailExec passes every step. Its finish (outputs that cannot be hashed, say) first calls end, when set, and
// then fails.
type finishFailExec struct{ end func() }

func (finishFailExec) step(context.Context, *config.Job, int, config.Step, io.Writer) (int, error) {
	return 0, nil
}

func (f finishFailExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	if f.end != nil {
		f.end()
	}
	return nil, errors.New("hashing outputs failed")
}

// A job whose steps passed but whose outputs could not be hashed is not tested since 0.4: idem failed, not the
// command (sched.Judge, design §7.1). It does not count for a queue limit (design §4.8.5). A job the run's end stopped
// while idem finished with it does not count either: after the queue limit ended a run in which a job had failed it
// is cancelled; a refusal marks its line; the run deadline stops it, as it does a working job.
func TestFinishFailureCountsUnlessTheRunEnded(t *testing.T) {
	cases := []struct {
		name                         string
		cause                        error // ends the run during finish; nil: the run goes on
		wantMarked, wantCancelled    bool
		wantLineCancelled, wantError bool
	}{
		{name: "run goes on"},
		{name: "queue limit after a failure", cause: &queueAfterFailure{failed: 1, job: "b", busy: &load.BusyError{}},
			wantCancelled: true, wantLineCancelled: true},
		{name: "machine busy", cause: &load.BusyError{}, wantLineCancelled: true},
		{name: "run deadline", cause: runDeadline{time.Minute}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
			mon, _ := enforceMon(t, take, 5*time.Second)
			cfg, _ := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {steps: [{run: x}]}}\n"))
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			var mu sync.Mutex
			var marked []string
			o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
				View: &ui.Plain{W: io.Discard}, Monitor: mon, Native: true, Alive: func(lock.Holder) bool { return true }, abort: func(error) {},
				failing: func(job string) { mu.Lock(); marked = append(marked, job); mu.Unlock() }}
			ex := finishFailExec{}
			if c.cause != nil {
				ex.end = func() { cancel(c.cause) }
			}
			r := runJob(ctx, o, ex, cfg.Jobs["a"])
			mon.Finish(load.RunEnd{})
			mu.Lock()
			got := slices.Equal(marked, []string{"a"})
			mu.Unlock()
			if got != c.wantMarked {
				t.Errorf("marked failing %v, want %v", marked, c.wantMarked)
			}
			if r.OK || r.Cancelled != c.wantCancelled || r.Failure() != c.wantError {
				t.Errorf("%+v: want cancelled %v, failed %v", r, c.wantCancelled, c.wantError)
			}
			// A cancelled job is not one idem could not run, as for a step the run's end stopped: a post-deploy step
			// takes its reason from the first job that could not run.
			if r.NotTested == c.wantCancelled {
				t.Errorf("%+v: not tested %v, want %v", r, r.NotTested, !c.wantCancelled)
			}
			ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
			n := 0
			for _, l := range ls {
				if l.Kind == metrics.KindJob {
					n++
					if l.Cancelled != c.wantLineCancelled {
						t.Errorf("line cancelled %v, want %v", l.Cancelled, c.wantLineCancelled)
					}
				}
			}
			if n != 1 {
				t.Errorf("%d job lines", n)
			}
		})
	}
}

// With the scheduler off there is no hang detection (design §4.8.6): nothing reads the container, and a silent job
// runs to its timeout, a failure as before §4.8.
func TestSchedulerOffHasNoHangWatcher(t *testing.T) {
	ex, f := newHangRig(flat)
	r := hangJob(t, nil, "{a: {timeout: 200ms, steps: [{run: x}]}}", hangWindow, ex, f)
	if n, _ := f.reads(); n != 0 || r.Hung || !r.Failure() || r.StoppedBy != StopTimeout {
		t.Errorf("%d reads, result %+v", n, r)
	}
}

// Design §4.8.10: the report needs to know which runs timed out. A job stopped by its own timeout or by the run
// deadline carries the mark on its metrics line; one that failed by itself does not.
func TestTimedOutJobLineIsMarked(t *testing.T) {
	cases := []struct {
		name  string
		yaml  string
		end   error // ends the run during the step; nil: it goes on
		block bool
		want  bool
	}{
		{name: "job timeout", yaml: "{a: {timeout: 50ms, steps: [{run: x}]}}", block: true, want: true},
		{name: "run deadline", yaml: "{a: {steps: [{run: x}]}}", end: runDeadline{time.Minute}, block: true, want: true},
		{name: "exit code", yaml: "{a: {steps: [{run: x}]}}"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
			mon, _ := enforceMon(t, take, 5*time.Second)
			cfg, err := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: " + c.yaml + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if c.end != nil {
				time.AfterFunc(50*time.Millisecond, func() { cancel(c.end) })
			}
			o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
				View: &ui.Plain{W: io.Discard}, Monitor: mon, Native: true, Alive: func(lock.Holder) bool { return true }, abort: func(error) {}}
			ex := &blockExec{block: map[string]bool{"a": c.block}, fail: map[string]int{"a": 1}}
			if r := runJob(ctx, o, ex, cfg.Jobs["a"]); r.OK {
				t.Fatalf("fixture: %+v passed", r)
			}
			mon.Finish(load.RunEnd{})
			ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
			for _, l := range ls {
				if l.Kind == metrics.KindJob && l.TimedOut != c.want {
					t.Errorf("line timed out %v, want %v", l.TimedOut, c.want)
				}
			}
		})
	}
}
