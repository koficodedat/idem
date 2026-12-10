package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/ui"
	"github.com/koficodedat/idem/internal/userconfig"
)

// The runner decides every job's verdict through sched.Judge, and records on the job's metrics line the facts it
// judged (design §4.8.9).

// recorded is the verdict a metrics outcome class names.
var recorded = map[string]sched.Verdict{
	sched.OutcomePass: sched.VerdictPass, sched.OutcomeGate: sched.VerdictFailure,
	sched.OutcomeLoadAffected: sched.VerdictFailure, sched.OutcomeCancelledDead: sched.VerdictFailure,
	sched.OutcomeResource: sched.VerdictResource, sched.OutcomeNotTested: sched.VerdictNotTested,
	sched.OutcomeBusy: sched.VerdictNotTested,
}

func observeMon(t *testing.T) *load.Monitor {
	return &load.Monitor{Mode: userconfig.Observe, Store: sched.Store{Dir: t.TempDir()}, MetricsDir: t.TempDir(), Repo: "r",
		RunID: "R", Idem: "0.0.0-dev"}
}

func jobLines(t *testing.T, mon *load.Monitor) []metrics.Line {
	t.Helper()
	ls, err := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var out []metrics.Line
	for _, l := range ls {
		if l.Kind == metrics.KindJob {
			out = append(out, l)
		}
	}
	return out
}

// runYAML runs job a of jobs (a YAML jobs map) natively with mon and ex under ctx; edit changes the options first
// (nil for none).
func runYAML(t *testing.T, ctx context.Context, mon *load.Monitor, ex executor, jobs string, edit func(*Options)) JobResult {
	t.Helper()
	cfg, err := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: " + jobs + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
		View: &ui.Plain{W: io.Discard}, Monitor: mon, Native: true, Alive: func(lock.Holder) bool { return true }, abort: func(error) {}}
	if edit != nil {
		edit(&o)
	}
	return runJob(ctx, o, ex, cfg.Jobs["a"])
}

// trapExec's steps wait for the stop idem sends and then exit 0, as a runner that traps SIGTERM does.
type trapExec struct{}

func (trapExec) step(ctx context.Context, _ *config.Job, _ int, _ config.Step, _ io.Writer) (int, error) {
	<-ctx.Done()
	return 0, nil
}

func (trapExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

// endDuring ends the run with cause once ready says the job is where the case needs it. It polls, with a hard
// deadline, so a slow machine cannot end the run before the job gets there.
func endDuring(cause error, ready func() bool) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	go func() {
		deadline := time.Now().Add(30 * time.Second)
		for !ready() && time.Now().Before(deadline) {
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
		}
		cancel(cause)
	}()
	return ctx, func() { close(done); cancel(nil) }
}

// enteredExec says when a step of the job has started.
type enteredExec struct {
	executor
	entered atomic.Bool
}

func (e *enteredExec) step(ctx context.Context, job *config.Job, i int, s config.Step, log io.Writer) (int, error) {
	e.entered.Store(true)
	return e.executor.step(ctx, job, i, s, log)
}

// killLineWritten reports whether mon's metrics hold a job line of a memory kill.
func killLineWritten(mon *load.Monitor) bool {
	ls, _ := metrics.Read(mon.MetricsDir, time.Now().Add(-time.Hour))
	for _, l := range ls {
		if l.Kind == metrics.KindJob && l.OOM {
			return true
		}
	}
	return false
}

func TestJobLineCarriesFacts(t *testing.T) {
	for _, c := range []struct {
		name   string
		jobs   string
		native bool
		net    bool
	}{
		{"network on", "{a: {network: true, steps: [{run: x}]}}", false, true},
		{"network off", "{a: {steps: [{run: x}]}}", false, false},
		{"native: the host's network", "{a: {steps: [{run: x}]}}", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			mon := observeMon(t)
			r := runYAML(t, context.Background(), mon, &seqExec{codes: []int{3}, errs: []error{nil}}, c.jobs, func(o *Options) { o.Native = c.native })
			if r.Exit == nil || *r.Exit != 3 || r.Net != c.net || r.Mode != "observe" || !r.Failure() {
				t.Errorf("result %+v", r)
			}
			ls := jobLines(t, mon)
			if len(ls) != 1 {
				t.Fatalf("%d job lines", len(ls))
			}
			l := ls[0]
			if l.Exit == nil || *l.Exit != 3 || l.Net != c.net || l.Lane != load.LaneLight || l.Hung || l.Outcome != sched.OutcomeGate {
				t.Errorf("line %+v", l)
			}
		})
	}
}

// For every line a job of each kind writes, the recorded outcome is Judge of the recorded facts, and
// the job's result has the same verdict.
func TestRecordedOutcomeIsJudgeOfFacts(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	timeout := "{a: {timeout: 50ms, steps: [{run: x}]}}"
	plain := "{a: {steps: [{run: x}]}}"
	waits := &killOnceExec{}
	cases := []struct {
		name    string
		enforce bool
		noRoom  bool // enforce, and the machine never has room: the queue limit refuses the job
		jobs    string
		session bool // run every job of jobs in a session, not job a alone
		ex      executor
		cause   error         // ends the run while the step works; nil: it goes on
		ended   bool          // the run had ended before the job could start
		retry   *killOnceExec // enforce: after this executor's memory kill, the machine never has memory for the retry
		want    sched.Verdict
		wantRun string // the run line's outcome, when set
	}{
		{name: "pass", ex: &seqExec{codes: []int{0}, errs: []error{nil}}, want: sched.VerdictPass},
		{name: "exit 1", ex: &seqExec{codes: []int{1}, errs: []error{nil}}, want: sched.VerdictFailure},
		{name: "timeout in observe", jobs: timeout, ex: trapExec{}, want: sched.VerdictNotTested},
		{name: "Docker could not start", ex: &seqExec{codes: []int{125}, errs: []error{&docker.StartError{Code: 125, Msg: "boom"}}},
			want: sched.VerdictNotTested},
		{name: "interrupt", ex: trapExec{}, cause: errors.New("interrupt"), want: sched.VerdictNotTested},
		{name: "outputs not hashed", ex: finishFailExec{}, want: sched.VerdictNotTested},
		{name: "Docker failed during the step", ex: &seqExec{codes: []int{0}, errs: []error{errors.New("docker exploded")}},
			want: sched.VerdictNotTested},
		{name: "cancelled by a queue limit after a failure", enforce: true, ex: trapExec{},
			cause: &queueAfterFailure{failed: 1, job: "b", busy: &load.BusyError{}}, want: sched.VerdictNotTested},
		{name: "stopped by a refusal", enforce: true, ex: trapExec{}, cause: &load.BusyError{}, want: sched.VerdictNotTested},
		{name: "the run deadline", ex: trapExec{}, cause: runDeadline{time.Minute}, want: sched.VerdictNotTested},
		{name: "never started", enforce: true, ex: trapExec{}, ended: true, want: sched.VerdictNotTested},
		{name: "memory kill in observe", ex: &fakeExec{ooms: 1}, want: sched.VerdictResource},
		{name: "memory kill, the retry passes", enforce: true, ex: &fakeExec{ooms: 1}, want: sched.VerdictPass},
		{name: "memory kill, the retry could not start", enforce: true,
			ex:   &seqExec{codes: []int{137, 125}, errs: []error{&oomError{limit: 1 << 30}, &docker.StartError{Code: 125, Msg: "boom"}}},
			want: sched.VerdictNotTested},
		{name: "refused for room", enforce: true, noRoom: true, ex: trapExec{}, want: sched.VerdictNotTested},
		{name: "memory kill, the run deadline kept the retry from starting", retry: waits, ex: waits,
			cause: runDeadline{time.Minute}, want: sched.VerdictNotTested},
		{name: "a memory kill beside a failure", session: true, jobs: "{a: {steps: [{run: x}]}, b: {steps: [{run: x}]}}",
			ex:   byJobExec{"a": {code: 137, stepErr: &oomError{limit: 1 << 30}}, "b": {code: 1}},
			want: sched.VerdictResource, wantRun: sched.OutcomeResource},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mon := observeMon(t)
			switch {
			case c.noRoom:
				one := func(context.Context) (sched.Sample, error) { return roomFor(1), nil }
				mon, _ = enforceMon(t, one, 100*time.Millisecond)
				// Another process's job holds the only slot for the whole case.
				h, err := mon.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma"}, sched.OnHost, sched.Light, oneJob.Mem, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
			case c.retry != nil:
				mon, _ = enforceMon(t, func(context.Context) (sched.Sample, error) {
					s := roomFor(4)
					if c.retry.killed.Load() {
						s.MemPressure = sched.CriticalPressure
					}
					return s, nil
				}, 20*time.Second)
			case c.enforce:
				mon, _ = enforceMon(t, take, 5*time.Second)
			}
			jobs := c.jobs
			if jobs == "" {
				jobs = plain
			}
			ctx, stop := context.Background(), func() {}
			ex := c.ex
			if c.cause != nil {
				// A memory-killed job's run ends once the kill's line is written (the retry then waits for memory);
				// any other case ends once a step has started.
				ready := func() bool { return killLineWritten(mon) }
				if c.retry == nil {
					entered := &enteredExec{executor: c.ex}
					ex, ready = entered, entered.entered.Load
				}
				ctx, stop = endDuring(c.cause, ready)
			}
			defer stop()
			var results []JobResult
			if c.session {
				o := sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: "+jobs+"\n")
				o.Monitor = mon
				res, err := fakeSession(t, o, ex).RunJobs(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				results = res.Jobs
			} else {
				results = append(results, runYAML(t, ctx, mon, ex, jobs, func(o *Options) {
					if c.ended {
						o.ended = func() bool { return true }
					}
				}))
			}
			out := mon.Finish(load.RunEnd{Total: len(results)})
			if c.wantRun != "" && out != c.wantRun {
				t.Errorf("run outcome %s, want %s", out, c.wantRun)
			}
			ls := jobLines(t, mon)
			if len(ls) == 0 {
				t.Fatal("no job line")
			}
			last := map[string]metrics.Line{}
			for _, l := range ls {
				last[l.Job] = l
				rec, ok := recorded[l.Outcome]
				if !ok {
					t.Errorf("line outcome %q names no verdict", l.Outcome)
				} else if got := sched.Judge(load.FactsFromLine(l)); got != rec {
					t.Errorf("line recorded %s (%s), judged %s: %+v", rec, l.Outcome, got, l)
				}
				if l.Lane == "" {
					t.Errorf("line records no lane: %+v", l)
				}
			}
			// Each job's result has the verdict its last line records; job a's is the one this case is about.
			for _, r := range results {
				// A retry that never started writes no line: the last line is the first attempt's kill, which it
				// records truly. The job's verdict is not that line's.
				if c.retry != nil {
					if last[r.Name].Outcome != sched.OutcomeResource || !last[r.Name].OOM {
						t.Errorf("%s: last line %+v, want the first attempt's memory kill", r.Name, last[r.Name])
					}
				} else if got, rec := r.Verdict(), recorded[last[r.Name].Outcome]; got != rec {
					t.Errorf("%s: result %s, last line %s: %+v", r.Name, got, last[r.Name].Outcome, r)
				}
				if r.Name == "a" && r.Verdict() != c.want {
					t.Errorf("result %s, want %s: %+v", r.Verdict(), c.want, r)
				}
			}
		})
	}
}

// The rulings on what Judge is given. The scheduler mode is set on every result: none ("" would read as observe).
func TestResultRecordsTheModeItRanUnder(t *testing.T) {
	ok := &seqExec{codes: []int{0}, errs: []error{nil}}
	plain := "{a: {steps: [{run: x}]}}"
	if r := runYAML(t, context.Background(), nil, ok, plain, nil); r.Mode != "off" {
		t.Errorf("no monitor: mode %q, want off", r.Mode)
	}
	if r := runYAML(t, context.Background(), observeMon(t), ok, plain, nil); r.Mode != "observe" {
		t.Errorf("observe: mode %q", r.Mode)
	}
}

// A clock stop is a fact in every mode. With the scheduler off it stays a failure, as before §4.8: the job is failed
// and not labeled too slow. In observe it is not tested. Either way its exit is nil, though a runner that traps
// SIGTERM exits 0 after the stop.
func TestClockStopIsAFactInEveryMode(t *testing.T) {
	for _, c := range []struct {
		mon     *load.Monitor
		failure bool
		label   string
	}{
		{nil, true, ""},
		{observeMon(t), false, StopTimeout},
	} {
		r := runYAML(t, context.Background(), c.mon, trapExec{}, "{a: {timeout: 50ms, steps: [{run: x}]}}", nil)
		if r.StoppedBy != StopTimeout || r.Exit != nil || r.Hung || r.Failure() != c.failure || r.Stop != c.label {
			t.Errorf("%s: %+v: want stopped by its timeout, exit nil, failure %v, label %q", r.Mode, r, c.failure, c.label)
		}
	}
}

// An idem or Docker error after the steps exited 0 is not tested in every mode, also with the scheduler off; it does
// not count as failing for a queue limit. A step's own non-zero exit stands when idem then fails.
func TestIdemErrorIsNotTestedInEveryMode(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	enforce, _ := enforceMon(t, take, 5*time.Second)
	for _, mon := range []*load.Monitor{nil, observeMon(t), enforce} {
		for _, c := range []struct {
			name    string
			ex      executor
			failure bool
		}{
			{"outputs not hashed after exit 0", finishFailExec{}, false},
			{"Docker failed during the step", &seqExec{codes: []int{0}, errs: []error{errors.New("docker exploded")}}, false},
			{"exit 1, then outputs not hashed", &scriptedExec{code: 1, finishErr: errors.New("hashing outputs failed")}, true},
		} {
			var marked []string
			r := runYAML(t, context.Background(), mon, c.ex, "{a: {steps: [{run: x}]}}", func(o *Options) {
				o.failing = func(job string) { marked = append(marked, job) }
			})
			res := &Result{Jobs: []JobResult{r}}
			if r.Failure() != c.failure || (len(marked) == 1) != c.failure {
				t.Errorf("%s, %s: failure %v, marked %v: %+v", r.Mode, c.name, r.Failure(), marked, r)
			}
			if u := res.Untested([]string{"a"}); IsNotTested(u) == c.failure {
				t.Errorf("%s, %s: untested %v", r.Mode, c.name, u)
			}
		}
	}
}

// A memory kill keeps what it did before 0.4. In observe it is not retried, and it is a failure of the run (classed
// resource). In enforce the retry's line is attempt 1 and decides.
func TestMemoryKillAttempts(t *testing.T) {
	obs := observeMon(t)
	if r := runYAML(t, context.Background(), obs, &fakeExec{ooms: 1}, "{a: {steps: [{run: x}]}}", nil); !r.Failure() || r.Exit != nil {
		t.Errorf("observe: %+v: want a failure with no exit", r)
	}
	take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
	mon, _ := enforceMon(t, take, 5*time.Second)
	r := runYAML(t, context.Background(), mon, &fakeExec{ooms: 1}, "{a: {steps: [{run: x}]}}", nil)
	if r.Failure() || r.Verdict() != sched.VerdictPass {
		t.Errorf("enforce: %+v: the retry passed", r)
	}
	ls := jobLines(t, mon)
	if len(ls) != 2 || !ls[0].OOM || ls[0].Attempt != 0 || ls[0].Exit != nil || ls[0].Outcome != sched.OutcomeResource ||
		ls[1].OOM || ls[1].Attempt != 1 || ls[1].Exit == nil || *ls[1].Exit != 0 || ls[1].Outcome != sched.OutcomePass {
		t.Errorf("lines %+v", ls)
	}
}
