package runner

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sample"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

// busyCores is a monitor whose every container sample says each of the run's jobs uses cpu cores, on a 12-core host.
func busyCores(t *testing.T, mode userconfig.Mode, cpu float64) *load.Monitor {
	t.Helper()
	take := func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 64 << 30}, VMCap: sched.Pool{CPU: 12, Mem: 32 << 30}, MemPressure: 2}, nil
	}
	m := &load.Monitor{Mode: mode, Store: sched.Store{Dir: t.TempDir(), Sample: take, Spacing: time.Millisecond, PollMin: 5 * time.Millisecond,
		PollMax: 20 * time.Millisecond, Heartbeat: 20 * time.Millisecond}, MetricsDir: t.TempDir(), Repo: "r", Sha: "abc", RunID: "R",
		Poll: 10 * time.Millisecond, Take: take, Queue: 5 * time.Second, Ceiling: 0.85, Now: time.Now}
	m.Stats = func(context.Context) ([]sample.RunStat, error) {
		var out []sample.RunStat
		for _, j := range []string{"slow", "bad", "ok", "e2e"} {
			out = append(out, sample.RunStat{ContainerStat: sample.ContainerStat{Name: "idem-R-" + j + "-0", CPU: cpu}, Run: "R"})
		}
		return out, nil
	}
	return m
}

const slowYAML = "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n" +
	"  slow: {timeout: 200ms, steps: [{run: x}]}\n  bad: {steps: [{run: x}]}\n  ok: {steps: [{run: x}]}\n"

// runSlow runs the jobs named (all when none) of slowYAML: slow blocks past its 200 ms timeout, bad exits 1 after
// waiting for slow's timeout to have passed, ok exits 0.
func runSlow(t *testing.T, mon *load.Monitor, names ...string) (*Result, error) {
	t.Helper()
	o := sessionOptions(t, slowYAML)
	o.Monitor = mon
	ex := &blockExec{block: map[string]bool{"slow": true}, fail: map[string]int{"bad": 1}}
	s := fakeSession(t, o, ex)
	s.o.Native = false // the jobs stand for containers, which the monitor samples (a native job has no samples)
	res, err := s.RunJobs(context.Background(), names)
	mon.Finish(load.RunEnd{})
	return res, err
}

// Design §7.1: in observe and enforce a job its own timeout stopped is not tested, not failed. The run is a
// *SlowError naming the job, how long it ran and the CPU it used of the machine's cores. With the scheduler off it is
// a failure, as before.
func TestJobTimeoutIsNotTested(t *testing.T) {
	for _, mode := range []userconfig.Mode{userconfig.Observe, userconfig.Enforce} {
		t.Run(string(mode), func(t *testing.T) {
			res, err := runSlow(t, busyCores(t, mode, 5.9), "slow", "ok")
			if err != nil || res.OK {
				t.Fatalf("err %v, ok %v", err, res.OK)
			}
			order := []string{"slow", "bad", "ok"}
			if f := res.Failed(order); len(f) != 0 {
				t.Errorf("failed %v: a job its timeout stopped is not a failure", f)
			}
			if s := res.Slow(order); !reflect.DeepEqual(s, []string{"slow"}) {
				t.Errorf("stopped %v", s)
			}
			u := res.Untested(order)
			var se *SlowError
			if !errors.As(u, &se) || se.Stop() != StopTimeout || !reflect.DeepEqual(se.Names(), []string{"slow"}) {
				t.Fatalf("untested %v", u)
			}
			if !strings.HasPrefix(u.Error(), "not tested: too slow on this machine: slow reached its 200ms timeout, ran ") || !strings.HasSuffix(u.Error(), "ms with 5.9 of 12.0 cores") ||
				strings.Contains(u.Error(), "\n") {
				t.Errorf("message %q", u.Error())
			}
			if j := jobNamed(res, "slow"); j.Stop != StopTimeout || j.Failure() || !strings.Contains(j.Reason, "timed out after 200ms, not tested") {
				t.Errorf("slow %+v", j)
			}
		})
	}
	t.Run("off", func(t *testing.T) {
		res, err := runSlow(t, nil, "slow", "ok")
		if err != nil || res.OK {
			t.Fatalf("err %v, ok %v", err, res.OK)
		}
		if f := res.Failed([]string{"slow", "ok"}); !reflect.DeepEqual(f, []string{"slow"}) || res.Untested([]string{"slow", "ok"}) != nil {
			t.Errorf("off: failed %v, untested %v: want the timeout to stay a failure", f, res.Untested(nil))
		}
	})
}

// A real failure beside a job a clock stopped is an ordinary failed run that names only the real failure.
func TestRealFailureBesideATimeoutIsAFailure(t *testing.T) {
	res, err := runSlow(t, busyCores(t, userconfig.Observe, 1))
	if err != nil || res.OK {
		t.Fatalf("err %v, ok %v", err, res.OK)
	}
	order := []string{"slow", "bad", "ok"}
	if f, s := res.Failed(order), res.Slow(order); !reflect.DeepEqual(f, []string{"bad"}) || !reflect.DeepEqual(s, []string{"slow"}) {
		t.Errorf("failed %v, stopped %v", f, s)
	}
	if u := res.Untested(order); u != nil {
		t.Errorf("untested %v: a real failure makes it a failed run", u)
	}
}

// A job its timeout stopped does not count as failing for a queue limit (design §4.8.5): a later refusal is machine
// busy, not an ordinary failure.
func TestTimedOutJobDoesNotCountAsFailing(t *testing.T) {
	var mu sync.Mutex
	var marked []string
	mon := busyCores(t, userconfig.Observe, 1)
	r := runOneWith(t, mon, &blockExec{block: map[string]bool{"a": true}}, func(o *Options) {
		o.Config.Jobs["a"].Timeout = 50 * time.Millisecond
		o.failing = func(job string) { mu.Lock(); marked = append(marked, job); mu.Unlock() }
	})
	mon.Finish(load.RunEnd{})
	if r.Stop != StopTimeout || r.Failure() {
		t.Errorf("%+v", r)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(marked) != 0 {
		t.Errorf("marked failing: %v", marked)
	}
}

// The job's metrics line says what stopped it, is not tested, and carries the CPU work it did; a job that ended by
// itself has no stop and its own outcome.
func TestClockStopMetricsLine(t *testing.T) {
	mon := busyCores(t, userconfig.Observe, 2)
	if _, err := runSlow(t, mon, "slow", "ok"); err != nil {
		t.Fatal(err)
	}
	ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	by := map[string]metrics.Line{}
	for _, l := range ls {
		by[l.Job] = l
	}
	if l := by["slow"]; l.Stop != StopTimeout || l.Outcome != sched.OutcomeNotTested || !l.TimedOut || l.WorkCPU <= 0 || l.WorkCPU != l.CPUMean*float64(l.DurMs)/1000 {
		t.Errorf("slow line %+v", l)
	}
	if l := by["ok"]; l.Stop != "" || l.Outcome != sched.OutcomePass {
		t.Errorf("ok line %+v", l)
	}
}

// How a clock-stopped job's CPU is told when a figure is missing: always one line.
func TestRanWithSaysWhatIsUnknown(t *testing.T) {
	cases := []struct {
		u    load.Usage
		stop string
		want string
	}{
		{load.Usage{CPU: 5.9, Cores: 12, Samples: 3}, StopTimeout, "ran 8m0s with 5.9 of 12.0 cores"},
		{load.Usage{CPU: 5.9, Samples: 3}, StopTimeout, "ran 8m0s with 5.9 cores"},
		{load.Usage{Cores: 12}, StopTimeout, "ran 8m0s on 12.0 cores, CPU use unknown"},
		{load.Usage{}, StopTimeout, "ran 8m0s, CPU use unknown"},
		{load.Usage{CPU: 0.1, Cores: 12, Samples: 9}, StopRunDeadline, "ran 8m0s with 0.1 of 12.0 cores"},
	}
	for _, c := range cases {
		if got := (JobResult{Ran: 8*time.Minute + 200*time.Millisecond, Usage: c.u, Stop: c.stop}).ranWith(); got != c.want {
			t.Errorf("%+v: %q, want %q", c.u, got, c.want)
		}
	}
}

// Design §4.8.5: the run's message says what each unfinished job was doing. A job its own timeout stopped was too
// slow on this machine; one working or waiting when the run deadline fell ran out of push time.
func TestSlowErrorNamesEachJob(t *testing.T) {
	e := &SlowError{Limit: 9 * time.Minute, Jobs: []JobResult{
		{Name: "e2e", Stop: StopTimeout, Limit: 8 * time.Minute, Ran: 8 * time.Minute, Usage: load.Usage{CPU: 5.9, Cores: 12, Samples: 90}},
		{Name: "unit", Stop: StopRunDeadline, Limit: 9 * time.Minute, Ran: 70 * time.Second},
	}, Waiting: []JobResult{
		{Name: "lint", NotStarted: true, Duration: 6*time.Minute + 10*time.Second, Waiting: "the e2e lock, held by beta e2e @ 3f1c2ab"},
	}}
	want := "not tested: too slow on this machine: e2e reached its 8m0s timeout, ran 8m0s with 5.9 of 12.0 cores; " +
		"out of push time (limits.run 9m0s): unit ran 1m10s, CPU use unknown; lint waited 6m10s for the e2e lock, held by beta e2e @ 3f1c2ab, and never started"
	if e.Error() != want || e.Stop() != StopRunDeadline {
		t.Errorf("%q, stop %s", e.Error(), e.Stop())
	}
	// Only timeouts: too slow, and the stop is the timeout.
	e = &SlowError{Jobs: e.Jobs[:1]}
	if e.Error() != "not tested: too slow on this machine: e2e reached its 8m0s timeout, ran 8m0s with 5.9 of 12.0 cores" || e.Stop() != StopTimeout {
		t.Errorf("%q, stop %s", e.Error(), e.Stop())
	}
}

// Design §4.8.5: a job its own timeout stopped is too slow on this machine, and the message names the timeout.
func TestOwnTimeoutSaysTooSlow(t *testing.T) {
	res, err := runSlow(t, busyCores(t, userconfig.Enforce, 5.9), "slow", "ok")
	if err != nil {
		t.Fatal(err)
	}
	u := res.Untested([]string{"slow", "bad", "ok"})
	if !IsSlow(u) || !strings.HasPrefix(u.Error(), "not tested: too slow on this machine: slow reached its 200ms timeout, ran ") ||
		!strings.HasSuffix(u.Error(), " with 5.9 of 12.0 cores") || strings.Contains(u.Error(), "push time") {
		t.Errorf("untested %v", u)
	}
	if j := jobNamed(res, "slow"); j.Limit != 200*time.Millisecond {
		t.Errorf("slow %+v: want its timeout as the limit", j)
	}
}

// Design §4.8.5: a job still working when the run deadline falls ran out of push time; the message names limits.run,
// not the machine's speed.
func TestDeadlineWhileWorkingSaysOutOfPushTime(t *testing.T) {
	mon := busyCores(t, userconfig.Enforce, 5.9)
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 300ms}\njobs: {e2e: {steps: [{run: x}]}}\n")
	o.Monitor = mon
	s := fakeSession(t, o, &blockExec{block: map[string]bool{"e2e": true}})
	s.o.Native = false // a container job, which the monitor samples
	res, err := s.RunJobs(context.Background(), nil)
	mon.Finish(load.RunEnd{})
	if !errors.Is(err, ErrRunDeadline) || res == nil {
		t.Fatalf("err %v", err)
	}
	u := res.Untested([]string{"e2e"})
	var se *SlowError
	if !errors.As(u, &se) || se.Stop() != StopRunDeadline || !strings.HasPrefix(u.Error(), "not tested: out of push time (limits.run 300ms): e2e ran ") ||
		!strings.HasSuffix(u.Error(), " with 5.9 of 12.0 cores") || strings.Contains(u.Error(), "too slow") {
		t.Errorf("untested %v", u)
	}
	if j := jobNamed(res, "e2e"); j.Stop != StopRunDeadline || j.Limit != 300*time.Millisecond || j.Waiting != "" {
		t.Errorf("e2e %+v", j)
	}
}

// With the scheduler off the clock is as in 0.3.2: from the session's start, and a stop is a failure. A job working
// at the deadline is failed, not out of push time; a lock wait the deadline ends is no "out of push time" either.
func TestOffClockUnchanged(t *testing.T) {
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 300ms}\njobs: {e2e: {steps: [{run: x}]}}\n")
	s := fakeSession(t, o, &blockExec{block: map[string]bool{"e2e": true}})
	res, err := s.RunJobs(context.Background(), nil)
	order := []string{"e2e"}
	if !errors.Is(err, ErrRunDeadline) || res.OK || !reflect.DeepEqual(res.Failed(order), order) || res.Untested(order) != nil {
		t.Fatalf("off, working at the deadline: err %v, failed %v, untested %v", err, res.Failed(order), res.Untested(order))
	}
	if j := jobNamed(res, "e2e"); j.Stop != "" || j.StoppedBy != StopRunDeadline || j.Reason != "run stopped: run exceeded 300ms" {
		t.Errorf("e2e %+v", j)
	}

	res, err = runHeldLock(t, nil)
	if !errors.Is(err, ErrRunDeadline) || res.OK {
		t.Fatalf("off, a lock held for good: err %v", err)
	}
	if u := res.Untested(order); IsSlow(u) || len(res.NotStarted(order)) != 0 {
		t.Errorf("off, a lock wait at the deadline: untested %v, not started %v", u, res.NotStarted(order))
	}
}

// slowFinishExec passes every step at once and holds finish (copying artifacts, say) until the run ends, then returns
// nil, as containerExec.finish copies past a cancel.
type slowFinishExec struct{}

func (slowFinishExec) step(context.Context, *config.Job, int, config.Step, io.Writer) (int, error) {
	return 0, nil
}

func (slowFinishExec) finish(ctx context.Context, _ *config.Job, _ bool) (map[string]string, error) {
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
	}
	return nil, nil
}

// Review Focus 3, design §7.1: with a wall clock the deadline can fall while no job works. When it falls while idem
// finishes the last job, whose steps passed, and the finish still succeeds, every job passed and its outputs are
// complete: with the scheduler on (enforce too, since 0.4 on the same wall clock) the run passes, as limits.run is no
// verdict. With the scheduler off it is the deadline failure it was.
func TestDeadlineAfterAllPassedStillPasses(t *testing.T) {
	yaml := "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 200ms}\njobs: {a: {steps: [{run: x}]}}\n"
	for _, c := range []struct {
		name string
		mon  func(t *testing.T) *load.Monitor
		pass bool
	}{
		{"observe", func(t *testing.T) *load.Monitor { return busyCores(t, userconfig.Observe, 1) }, true},
		{"enforce", func(t *testing.T) *load.Monitor { return busyCores(t, userconfig.Enforce, 1) }, true},
		{"off", func(*testing.T) *load.Monitor { return nil }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := sessionOptions(t, yaml)
			o.Monitor = c.mon(t)
			s := fakeSession(t, o, slowFinishExec{})
			res, err := s.RunJobs(context.Background(), nil)
			o.Monitor.Finish(load.RunEnd{})
			if c.pass && (err != nil || !res.OK) {
				t.Errorf("err %v, ok %v: every job passed and finished", err, res.OK)
			}
			if !c.pass && (!errors.Is(err, ErrRunDeadline) || res.OK) {
				t.Errorf("off: err %v, ok %v: want the deadline failure as before", err, res.OK)
			}
		})
	}
}

// When limits.run kept every job from starting and none failed, the run is not tested and says, for each job, how
// long it waited and for what; its stop is the run deadline. A job of a later phase waited for nothing.
func TestSlowErrorForJobsThatNeverStarted(t *testing.T) {
	e := &SlowError{Limit: 9 * time.Minute, Waiting: []JobResult{
		{Name: "a", NotStarted: true, Duration: 2 * time.Second},
		{Name: "b", NotStarted: true, Duration: 5 * time.Minute, Waiting: "memory: vm mem: 9.1 GiB in use + 6.0 GiB wanted is over the 85% ceiling (14.9 GiB)"},
		{Name: "c", NotStarted: true},
	}}
	want := "not tested: out of push time (limits.run 9m0s): a waited 2s and never started; " +
		"b waited 5m0s for memory: vm mem: 9.1 GiB in use + 6.0 GiB wanted is over the 85% ceiling (14.9 GiB), and never started; c never started"
	if e.Error() != want || e.Stop() != StopRunDeadline || e.HangHint() != "" {
		t.Errorf("%q, stop %s", e.Error(), e.Stop())
	}
}

// A job a clock stopped keeps its log tail and path in the view, so a hang can be told from a slow job by reading it.
func TestTooSlowJobViewKeepsItsLog(t *testing.T) {
	j := viewJob(JobResult{Name: "e2e", Stop: StopTimeout, Reason: "timed out after 1s", LogPath: "/x/e2e.log"}, []string{"stuck"})
	if !j.Stopped || !j.TooSlow || len(j.LogTail) != 1 || j.LogPath != "/x/e2e.log" {
		t.Errorf("view %+v", j)
	}
}

// A job a signal stopped (the caller's cancel) is not tested: its metrics line says "interrupt", so the report keeps
// its partial work out, but its result has no stop (the run is interrupted, not too slow). A job that passed before
// keeps a plain line.
func TestInterruptedJobLineSaysInterrupt(t *testing.T) {
	mon := busyCores(t, userconfig.Observe, 2)
	o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n  ok: {steps: [{run: x}]}\n  slow: {needs: [ok], steps: [{run: x}]}\n")
	o.Monitor = mon
	s := fakeSession(t, o, &blockExec{block: map[string]bool{"slow": true}})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { defer cancel(); time.Sleep(300 * time.Millisecond) }()
	res, _ := s.RunJobs(ctx, nil)
	mon.Finish(load.RunEnd{})
	for _, j := range res.Jobs {
		if j.Stop != "" {
			t.Errorf("%s: result stop %q, want none", j.Name, j.Stop)
		}
	}
	ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	by := map[string]metrics.Line{}
	for _, l := range ls {
		by[l.Job] = l
	}
	if l := by["slow"]; l.Stop != StopInterrupt || l.Outcome != sched.OutcomeNotTested {
		t.Errorf("slow line %+v", l)
	}
	if l := by["ok"]; l.Stop != "" || l.Outcome != sched.OutcomePass {
		t.Errorf("ok line %+v", l)
	}
}
