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
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/ui"
)

// countExec counts the steps each job ran, fails the jobs in fail, and remembers the jobs it saw. It reads files
// from files, as a container session would, and counts the reads.
type countExec struct {
	fail  map[string]bool
	files map[string]string
	mu    sync.Mutex
	steps map[string]int
	jobs  []*config.Job
	reads []string

	discarded []string // the jobs whose containers were removed
}

func (f *countExec) step(_ context.Context, job *config.Job, _ int, _ config.Step, _ io.Writer) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.steps == nil {
		f.steps = map[string]int{}
	}
	f.steps[job.Name]++
	f.jobs = append(f.jobs, job)
	if f.fail[job.Name] {
		return 1, nil
	}
	return 0, nil
}

func (f *countExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

func (f *countExec) discard(_ context.Context, job string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.discarded = append(f.discarded, job)
}

func (f *countExec) readFile(_ context.Context, rel string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, rel)
	return []byte(f.files[rel]), nil
}

const sessionYAML = `version: 1
image: {ref: ghcr.io/o/r-ci}
jobs:
  build:
    steps: [{run: 'x'}, {run: 'y'}]
  e2e:
    needs: [build]
    steps: [{run: 'x'}]
  report:
    needs: [e2e]
    steps: [{run: 'x'}]
`

func sessionOptions(t *testing.T, yaml string) Options {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return Options{
		Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", Tree: "tree", Mode: plan.Full, Native: true, Parallel: 2,
		View: &ui.Plain{W: io.Discard}, RunID: "R", LockDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"),
		Alive: func(lock.Holder) bool { return true },
	}
}

// fakeSession opens a native session and swaps its executor for ex.
func fakeSession(t *testing.T, o Options, ex executor) *Session {
	t.Helper()
	s, err := Open(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.ex = ex
	return s
}

func names(rs []JobResult) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Name)
	}
	return out
}

func TestSessionRunsAJobOnce(t *testing.T) {
	ex := &countExec{}
	s := fakeSession(t, sessionOptions(t, sessionYAML), ex)
	if s.o.running == nil {
		t.Fatal("Open set no step counter: the hang rule could not tell that another job works (design §4.8.6)")
	}
	ctx := context.Background()
	r1, err := s.RunJobs(ctx, []string{"build"})
	if err != nil || !r1.OK || !reflect.DeepEqual(names(r1.Jobs), []string{"build"}) {
		t.Fatalf("first batch: %v %+v", err, r1)
	}
	r2, err := s.RunJobs(ctx, []string{"e2e"})
	if err != nil || !r2.OK {
		t.Fatalf("second batch: %v %+v", err, r2)
	}
	if got := names(r2.Jobs); !reflect.DeepEqual(got, []string{"e2e"}) {
		t.Errorf("second batch reported %v, want only e2e (build already passed)", got)
	}
	if ex.steps["build"] != 2 || ex.steps["e2e"] != 1 {
		t.Errorf("steps ran: %v, want build's two steps once and e2e's once", ex.steps)
	}
	// A batch whose jobs all passed earlier runs nothing and passes.
	r3, err := s.RunJobs(ctx, []string{"build"})
	if err != nil || !r3.OK || len(r3.Jobs) != 0 || ex.steps["build"] != 2 {
		t.Errorf("third batch: %v %+v steps %v", err, r3, ex.steps)
	}
}

func TestSessionSkipsDependentsOfAFailedJob(t *testing.T) {
	ex := &countExec{fail: map[string]bool{"build": true}}
	s := fakeSession(t, sessionOptions(t, sessionYAML), ex)
	ctx := context.Background()
	r1, err := s.RunJobs(ctx, []string{"build"})
	if err != nil || r1.OK {
		t.Fatalf("first batch: %v %+v", err, r1)
	}
	r2, err := s.RunJobs(ctx, []string{"report"})
	if err != nil || r2.OK {
		t.Fatalf("second batch: %v %+v", err, r2)
	}
	if ex.steps["build"] != 1 || ex.steps["e2e"] != 0 || ex.steps["report"] != 0 {
		t.Errorf("steps ran: %v, want only build's first step, once", ex.steps)
	}
	byName := map[string]JobResult{}
	for _, j := range r2.Jobs {
		byName[j.Name] = j
	}
	if e := byName["e2e"]; !e.Skipped || e.Reason != "needs build" {
		t.Errorf("e2e = %+v", e)
	}
	if r := byName["report"]; !r.Skipped || r.Reason != "needs e2e" {
		t.Errorf("report = %+v", r)
	}
	if got := r2.Failed([]string{"build", "e2e", "report"}); !reflect.DeepEqual(got, []string{"build"}) {
		t.Errorf("Failed = %v, want the earlier failure named again", got)
	}
}

func TestTargetEnvLayersBetweenConfigAndJob(t *testing.T) {
	c := &config.Config{Env: map[string]string{"A": "1"}}
	j := &config.Job{Env: map[string]string{"B": "3"}}
	target := map[string]string{"A": "2", "B": "2", "IDEM": "0", "IDEM_TREE": "spoofed"}
	got := jobEnv(c, target, j, config.Step{}, "tree123")
	want := map[string]string{"A": "2", "B": "3", "IDEM": "1", "IDEM_TREE": "tree123"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}

	// The same through a session's steps.
	yaml := "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nenv: {A: '1'}\njobs:\n" +
		"  a: {env: {B: '3'}, steps: [{run: 'test \"$A\" = 2 && test \"$B\" = 3 && test \"$IDEM\" = 1 && test \"$IDEM_TREE\" = tree'}]}\n"
	o := sessionOptions(t, yaml)
	o.Env = target
	res, err := Run(context.Background(), o)
	if err != nil || !res.OK {
		t.Fatalf("a step did not see the layered env: %v %+v", err, res)
	}
	// And a plain run never sees it.
	o = sessionOptions(t, "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nenv: {A: '1'}\njobs:\n  a: {steps: [{run: 'test \"$A\" = 1 && test -z \"$B\"'}]}\n")
	if res, err := Run(context.Background(), o); err != nil || !res.OK {
		t.Fatalf("a plain run: %v %+v", err, res)
	}
}

func TestPauseWrapsLockAndQueueWaits(t *testing.T) {
	yaml := "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {e2e: {exclusive: e2e, steps: [{run: 'x'}]}}\n"
	var mu sync.Mutex
	var events []string
	pause := func() func() {
		mu.Lock()
		events = append(events, "pause")
		mu.Unlock()
		return func() {
			mu.Lock()
			events = append(events, "resume")
			mu.Unlock()
		}
	}

	t.Run("admitted", func(t *testing.T) {
		events = nil
		take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
		mon, _ := enforceMon(t, take, 5*time.Second)
		o := sessionOptions(t, yaml)
		o.Monitor, o.Pause = mon, pause
		ex := &countExec{}
		s := fakeSession(t, o, ex)
		res, err := s.RunJobs(context.Background(), nil)
		if err != nil || !res.OK || ex.steps["e2e"] != 1 {
			t.Fatalf("%v %+v", err, res)
		}
		if want := []string{"pause", "resume", "pause", "resume"}; !reflect.DeepEqual(events, want) {
			t.Errorf("events %v, want %v (the lock wait, then the queue wait)", events, want)
		}
		mon.Finish(load.RunEnd{OK: true})
	})

	t.Run("lock wait refused", func(t *testing.T) {
		events = nil
		take := func(context.Context) (sched.Sample, error) { return roomFor(4), nil }
		mon, _ := enforceMon(t, take, 200*time.Millisecond)
		o := sessionOptions(t, yaml)
		o.Monitor, o.Pause = mon, pause
		rel, err := lock.Acquire(context.Background(), o.LockDir, "e2e", lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma"}, o.Alive, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer rel()
		s := fakeSession(t, o, &countExec{})
		if _, err := s.RunJobs(context.Background(), nil); !load.IsRefusal(err) {
			t.Fatalf("err = %v", err)
		}
		if want := []string{"pause", "resume"}; !reflect.DeepEqual(events, want) {
			t.Errorf("events %v, want %v (resumed although the wait failed)", events, want)
		}
	})
}

func TestNoRunClockWhenRunLimitNegative(t *testing.T) {
	yaml := "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 200ms}\njobs: {a: {steps: [{run: 'sleep 0.5'}]}}\n"
	o := sessionOptions(t, yaml)
	if _, err := Run(context.Background(), o); !errors.Is(err, ErrRunDeadline) {
		t.Fatalf("control: limits.run should end a plain run: %v", err)
	}
	o = sessionOptions(t, yaml)
	o.RunLimit = -1
	res, err := Run(context.Background(), o)
	if err != nil || !res.OK {
		t.Fatalf("no run clock, but the run was cut short: %v %+v", err, res)
	}
	o = sessionOptions(t, yaml)
	o.RunLimit = 2 * time.Second
	if res, err := Run(context.Background(), o); err != nil || !res.OK {
		t.Fatalf("RunLimit replaces limits.run: %v %+v", err, res)
	}
}

func TestReadFileRejectsEscapes(t *testing.T) {
	ex := &countExec{files: map[string]string{"dist/index.html": "<html>", "b": "bee"}}
	s := fakeSession(t, sessionOptions(t, sessionYAML), ex)
	ctx := context.Background()
	for _, bad := range []string{"../x", "/etc/passwd", "a/../../x", "..", "", ".", "./"} {
		if _, err := s.ReadFile(ctx, bad); err == nil {
			t.Errorf("ReadFile(%q) succeeded", bad)
		}
	}
	if len(ex.reads) != 0 {
		t.Errorf("an escaping path reached the executor: %v", ex.reads)
	}
	if b, err := s.ReadFile(ctx, "dist/index.html"); err != nil || string(b) != "<html>" {
		t.Errorf("ReadFile = %q, %v", b, err)
	}
	if b, err := s.ReadFile(ctx, "a/../b"); err != nil || string(b) != "bee" {
		t.Errorf("ReadFile(a/../b) = %q, %v", b, err)
	}

	native, err := Open(ctx, sessionOptions(t, sessionYAML))
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	if _, err := native.ReadFile(ctx, "dist/index.html"); err == nil || !strings.Contains(err.Error(), "container") {
		t.Errorf("a native session read a file: %v", err)
	}
}

func TestRunScriptIsASyntheticJob(t *testing.T) {
	ex := &countExec{}
	o := sessionOptions(t, sessionYAML)
	pauses := 0
	o.Pause = func() func() { pauses++; return nil }
	s := fakeSession(t, o, ex)
	ctx := context.Background()
	r1 := s.RunScript(ctx, "check", "curl -f https://example.dev")
	r2 := s.RunScript(ctx, "check", "true")
	r3 := s.RunScript(ctx, "build", "true") // a config job's name
	if !r1.OK || !r2.OK || !r3.OK {
		t.Fatalf("%+v %+v %+v", r1, r2, r3)
	}
	if r1.Name != "check" || r2.Name != "check-2" || r3.Name == "build" {
		t.Errorf("names %q %q %q: each script needs its own log and containers", r1.Name, r2.Name, r3.Name)
	}
	j := ex.jobs[0]
	if !j.Network || len(j.Needs) != 0 || j.Timeout != 0 || len(j.Steps) != 1 || j.Steps[0].Run != "curl -f https://example.dev" {
		t.Errorf("synthetic job %+v", j)
	}
	if _, err := os.Stat(r1.LogPath); err != nil {
		t.Errorf("no log: %v", err)
	}
	if pauses != 3 {
		t.Errorf("%d queue waits, want one per script", pauses)
	}
	// Scripts are not jobs: the config's build still runs.
	if res, err := s.RunJobs(ctx, []string{"build"}); err != nil || !res.OK || ex.steps["build"] != 2 {
		t.Errorf("%v %+v %v", err, res, ex.steps)
	}
}

// After Close nothing reaches the executor: a container step would start `docker run` on a removed volume, which
// Docker recreates without labels, and nothing would clean either up.
func TestCloseEndsTheSession(t *testing.T) {
	ex := &countExec{files: map[string]string{"a": "x"}}
	s := fakeSession(t, sessionOptions(t, sessionYAML), ex)
	ctx := context.Background()
	s.Close()
	s.Close() // twice is safe
	if res, err := s.RunJobs(ctx, []string{"build"}); err == nil || (res != nil && res.OK) {
		t.Errorf("RunJobs after Close: %v %+v", err, res)
	}
	if r := s.RunScript(ctx, "check", "true"); r.OK || !strings.Contains(r.Reason, "session closed") {
		t.Errorf("RunScript after Close: %+v", r)
	}
	if _, err := s.ReadFile(ctx, "a"); err == nil || !strings.Contains(err.Error(), "session closed") {
		t.Errorf("ReadFile after Close: %v", err)
	}
	if len(ex.jobs) != 0 || len(ex.reads) != 0 {
		t.Errorf("the executor was called after Close: steps %v reads %v", ex.steps, ex.reads)
	}
}

// os/exec copies a container's output with io.Copy: the cap must hold there, not only for direct writes.
func TestReadFileCapHoldsUnderIoCopy(t *testing.T) {
	b := &cappedBuffer{max: 4}
	if _, err := io.Copy(b, struct{ io.Reader }{strings.NewReader("12345")}); err != nil {
		t.Fatal(err)
	}
	if !b.over || string(b.Bytes()) != "1234" {
		t.Errorf("over=%v kept %q", b.over, b.Bytes())
	}
	exact := &cappedBuffer{max: 5}
	io.Copy(exact, struct{ io.Reader }{strings.NewReader("12345")})
	if exact.over || exact.String() != "12345" {
		t.Errorf("exactly max: over=%v kept %q", exact.over, exact.String())
	}
}

// doneView records the jobs the view finished and the ones it started.
type doneView struct {
	ui.Plain
	mu            sync.Mutex
	done, started []string
}

func (v *doneView) Done(j ui.Job) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.done = append(v.done, j.Name)
}

func (v *doneView) Started(n string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.started = append(v.started, n)
}

// A polled check runs many times: nothing is shown per attempt and each attempt's containers go at once, but the
// attempt that ends the step can be shown, from the one log.
func TestRunScriptPollIsQuietAndTidy(t *testing.T) {
	ex := &countExec{fail: map[string]bool{"check": true}}
	o := sessionOptions(t, sessionYAML)
	v := &doneView{Plain: ui.Plain{W: io.Discard}}
	o.View = v
	s := fakeSession(t, o, ex)
	ctx := context.Background()
	var last JobResult
	for i := 0; i < 4; i++ {
		last = s.RunScriptPoll(ctx, "check", "false")
		if last.OK || last.Name != "check" {
			t.Fatalf("attempt %d: %+v", i, last)
		}
	}
	if len(v.done) != 0 || len(v.started) != 0 {
		t.Errorf("polls were shown: done %v started %v", v.done, v.started)
	}
	if len(ex.discarded) != 4 {
		t.Errorf("%d container removals, want one per attempt: %v", len(ex.discarded), ex.discarded)
	}
	s.ShowScript(last)
	if !reflect.DeepEqual(v.done, []string{"check"}) {
		t.Errorf("shown %v, want the one attempt", v.done)
	}
	if r := s.RunScript(ctx, "check", "true"); r.Name == "check" {
		t.Errorf("a plain script reused the poll's name %q", r.Name)
	}
}

// stallingDocker is a docker stand-in whose `rm` never returns and whose `run` prints "hello".
func stallingDocker(t *testing.T) *docker.CLI {
	bin := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\ncase \"$1\" in\n  rm) exec sleep 20 ;;\n  run) echo hello ;;\nesac\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &docker.CLI{Bin: bin, Host: "test"}
}

// The containers a poll or a read leaves are removed at once, past a cancel, but a `docker rm` that stalls must
// not hold the attempt: it stops at removeTimeout, and Close removes what is left.
func TestImmediateRemoveIsBounded(t *testing.T) {
	defer func(d time.Duration) { removeTimeout = d }(removeTimeout)
	removeTimeout = 300 * time.Millisecond
	c := &containerExec{o: Options{Docker: stallingDocker(t), RunID: "r1"}, image: "img", volume: "vol", holder: "h",
		byJob: map[string][]string{"wait-1": {"idem-r1-wait-1"}}}
	for _, step := range []struct {
		name string
		run  func(ctx context.Context)
	}{
		{"discard", func(ctx context.Context) { c.discard(ctx, "wait-1") }},
		{"readFile", func(ctx context.Context) {
			if b, err := c.readFile(ctx, "dist/index.html"); err != nil || strings.TrimSpace(string(b)) != "hello" {
				t.Errorf("readFile = %q, %v", b, err)
			}
		}},
	} {
		t.Run(step.name, func(t *testing.T) {
			start := time.Now()
			step.run(context.Background())
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("%s took %s", step.name, took)
			}
		})
	}
}

// scriptedExec answers every step with code and stepErr, and every finish with finishErr.
type scriptedExec struct {
	code      int
	stepErr   error
	finishErr error
}

func (e *scriptedExec) step(context.Context, *config.Job, int, config.Step, io.Writer) (int, error) {
	return e.code, e.stepErr
}

func (e *scriptedExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, e.finishErr
}

// A job that failed because idem or Docker could not run it is marked NotTested; one whose command failed is not.
func TestNotTestedMarksAJobThatCouldNotRun(t *testing.T) {
	for _, c := range []struct {
		name      string
		ex        *scriptedExec
		noLog     bool
		notTested bool
	}{
		{"its command failed", &scriptedExec{code: 1}, false, false},
		{"Docker failed", &scriptedExec{code: 125, stepErr: errors.New("docker run failed (exit 125)")}, false, true},
		{"outputs not hashed", &scriptedExec{finishErr: errors.New("hashing outputs failed")}, false, true},
		{"no log file", &scriptedExec{}, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := sessionOptions(t, sessionYAML)
			s := fakeSession(t, o, c.ex)
			if c.noLog {
				if err := os.Chmod(o.LogDir, 0o500); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(o.LogDir, 0o755)
			}
			res, err := s.RunJobs(context.Background(), []string{"build"})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Jobs) != 1 || res.Jobs[0].OK || res.Jobs[0].NotTested != c.notTested {
				t.Errorf("jobs %+v, want build failed with NotTested %v", res.Jobs, c.notTested)
			}
		})
	}
}

// byJobExec answers each job's steps from its own scriptedExec; a job it does not list passes.
type byJobExec map[string]*scriptedExec

func (e byJobExec) step(ctx context.Context, job *config.Job, i int, s config.Step, log io.Writer) (int, error) {
	if x := e[job.Name]; x != nil {
		return x.step(ctx, job, i, s, log)
	}
	return 0, nil
}

func (e byJobExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

const tooPrecise = `invalid argument "1.5087000000000002" for "--cpus" flag: value is too precise`

// A job whose container Docker could not start never started: it is not tested, not failed, and a run with no
// other failure is not tested (design §7.1). A step's own exit code 125, 126 or 127 is the job's failure.
func TestDockerStartFailureIsNotTestedNotFailed(t *testing.T) {
	const yaml = "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n  boot: {steps: [{run: x}]}\n  step: {steps: [{run: x}]}\n"
	order := []string{"boot", "step"}
	startErr := &scriptedExec{code: 125, stepErr: &docker.StartError{Code: 125, Msg: tooPrecise}}
	for _, c := range []struct {
		name       string
		ex         byJobExec
		failed     []string
		notStarted []string
		untested   bool
	}{
		{"docker could not start one job", byJobExec{"boot": startErr}, nil, []string{"boot"}, true},
		{"the runtime could not start sh", byJobExec{"boot": {code: 127, stepErr: &docker.StartError{Code: 127, Msg: "exec: sh: not found"}}}, nil, []string{"boot"}, true},
		{"a step's own 127", byJobExec{"step": {code: 127}}, []string{"step"}, nil, false},
		{"a step's own 125", byJobExec{"step": {code: 125}}, []string{"step"}, nil, false},
		{"a real failure beside it", byJobExec{"boot": startErr, "step": {code: 127}}, []string{"step"}, []string{"boot"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := fakeSession(t, sessionOptions(t, yaml), c.ex)
			res, err := s.RunJobs(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.OK {
				t.Error("run OK")
			}
			if got := res.Failed(order); !reflect.DeepEqual(got, c.failed) {
				t.Errorf("Failed = %v, want %v", got, c.failed)
			}
			if got := res.NotStarted(order); !reflect.DeepEqual(got, c.notStarted) {
				t.Errorf("NotStarted = %v, want %v", got, c.notStarted)
			}
			nt := res.Untested(order)
			if (nt != nil) != c.untested || (nt != nil && !IsNotTested(nt)) {
				t.Fatalf("Untested = %v, want not tested %v", nt, c.untested)
			}
			for _, j := range res.Jobs {
				if j.Name == "boot" && c.ex["boot"] != nil {
					if !j.NotTested || !j.StartFailed || !strings.HasPrefix(j.Reason, "docker could not start the container") {
						t.Errorf("boot = %+v", j)
					}
				}
			}
			if nt != nil && (!strings.Contains(nt.Error(), "boot") || !strings.Contains(nt.Error(), "docker could not start the container")) {
				t.Errorf("message %q", nt)
			}
		})
	}
}
