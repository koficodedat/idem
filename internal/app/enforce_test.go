package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/sched"
)

// idemRun runs the real binary in the test repo with the given user config and returns its exit code and output.
func (e *env) idemRun(userConfig string, args ...string) (int, string) {
	e.t.Helper()
	cfgDir := filepath.Join(filepath.Dir(e.work), "config")
	_ = os.MkdirAll(filepath.Join(cfgDir, "idem"), 0o755)
	if err := os.WriteFile(filepath.Join(cfgDir, "idem", "config.yml"), []byte(userConfig), 0o644); err != nil {
		e.t.Fatal(err)
	}
	cmd := exec.Command(idemBin, append([]string{"run"}, args...)...)
	cmd.Dir, cmd.Env = e.work, append(os.Environ(), append(e.vars, "XDG_CONFIG_HOME="+cfgDir)...)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return code, string(out)
}

func (e *env) stateDir() string {
	for _, v := range e.vars {
		if d, ok := strings.CutPrefix(v, "XDG_STATE_HOME="); ok {
			return filepath.Join(d, "idem")
		}
	}
	e.t.Fatal("no XDG_STATE_HOME")
	return ""
}

// A machine that stays busy refuses the run with exit 3: nothing is recorded as a failed gate or a pass, so the
// last good record and any status stay as they were (design §4.8.5, Review Focus 6).
func TestEnforceRefusesABusyMachineWithExit3AndNoRecord(t *testing.T) {
	e := setupEnv(t, nil, true)
	e.commit("limits.txt")
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte("version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: "+fakeDigest+"\n  platforms: {linux/arm64: "+fakeDigest+"}\nlimits: {queue: 1s}\njobs: {a: {steps: [{run: 'true'}]}}\n"), 0o644)
	e.mustGit("add", ".idem.yml")
	e.mustGit("commit", "-q", "-m", "queue 1s")
	head := e.mustGit("rev-parse", "HEAD")

	// Another idem job (this test process stays alive) holds far more than the machine has.
	st := sched.Store{Dir: filepath.Join(e.stateDir(), "sched")}
	h, err := st.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef"}, sched.OnHost, sched.Light, 1<<50, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()

	code, out := e.idemRun("scheduler: enforce\n", "--native")
	if code != 3 || !strings.Contains(out, "machine busy") || !strings.Contains(out, "gamma") {
		t.Fatalf("exit %d, want 3 with the holders named:\n%s", code, out)
	}
	runs, err := e.store().Runs(head)
	if err != nil || len(runs) != 0 {
		t.Errorf("a refused run left records: %v %v", runs, err)
	}
	ls, _ := metrics.Read(filepath.Join(e.stateDir(), "metrics"), time.Now().Add(-time.Hour))
	busy := 0
	for _, l := range ls {
		if l.Outcome == sched.OutcomeBusy {
			busy++
		}
	}
	if busy != 2 { // the job's line and the run's line
		t.Errorf("%d machine-busy lines: %+v", busy, ls)
	}

	// The same machine in observe mode runs the job: only enforce refuses.
	code, out = e.idemRun("scheduler: observe\n", "--native")
	if code != 0 {
		t.Errorf("observe: exit %d\n%s", code, out)
	}
}

// Design §4.8.5: when the queue limit ends a wait after a job already failed, the run is an ordinary failed run. It
// writes its record (so the failure blocks attest) and exits 1; the job that never started is not named as failed.
func TestQueueLimitAfterAFailedJobRecordsAFailure(t *testing.T) {
	e := setupEnv(t, nil, true)
	e.commit("limits.txt")
	// a asks for more than any machine has, so it is admitted only with no other lease held; it fails. b then waits
	// for a lock another repo holds past limits.queue. The machine reading is a fake, so the host's own load and
	// memory pressure cannot decide whether a is admitted.
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte("version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: "+fakeDigest+"\n  platforms: {linux/arm64: "+fakeDigest+"}\nlimits: {queue: 500ms}\n"+
		"jobs:\n  a: {weight: {cpu: 256, mem: 64m}, steps: [{run: 'exit 1'}]}\n  b: {exclusive: shared, steps: [{run: 'true'}]}\n"), 0o644)
	e.mustGit("add", ".idem.yml")
	e.mustGit("commit", "-q", "-m", "a fails, b waits")
	head := e.mustGit("rev-parse", "HEAD")

	rel, err := lock.Acquire(context.Background(), filepath.Join(e.stateDir(), "locks"), "shared",
		lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef"}, func(lock.Holder) bool { return true }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	cfgDir := filepath.Join(filepath.Dir(e.work), "config")
	_ = os.MkdirAll(filepath.Join(cfgDir, "idem"), 0o755)
	if err := os.WriteFile(filepath.Join(cfgDir, "idem", "config.yml"), []byte("scheduler: enforce\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_STATE_HOME", filepath.Dir(e.stateDir()))
	var out strings.Builder
	a, err := Open(e.work, &out)
	if err != nil {
		t.Fatal(err)
	}
	a.sample = func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, Host: sched.Pool{CPU: 1, Mem: 4 << 30}}, nil
	}
	oc, err := a.Run(context.Background(), RunOptions{Sha: head, Native: true, Parallel: 1})
	if oc == nil || oc.Result == nil || load.IsRefusal(err) || err == nil || !strings.Contains(err.Error(), "b never started") {
		t.Fatalf("outcome %+v, err %v: want an ordinary failure naming the job that never started", oc, err)
	}
	runs, err := e.store().Runs(head)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs %v %v", runs, err)
	}
	if r := runs[0]; r.OK || !reflect.DeepEqual(r.Failed, []string{"a"}) || !reflect.DeepEqual(r.NotStarted, []string{"b"}) {
		t.Errorf("record ok=%v failed=%v notStarted=%v", r.OK, r.Failed, r.NotStarted)
	}
	ls, _ := metrics.Read(filepath.Join(e.stateDir(), "metrics"), time.Now().Add(-time.Hour))
	var run *metrics.Line
	for i := range ls {
		if ls[i].Kind == metrics.KindRun {
			run = &ls[i]
		}
	}
	if run == nil || run.Outcome == sched.OutcomeBusy || run.Outcome == sched.OutcomePass || run.JobsNotStarted != 1 {
		t.Errorf("run line %+v", run)
	}
}

// The last line names the jobs the run's end stopped, apart from the failed ones (design §4.8.5).
func TestStoppedNamesNotStartedAndCancelledJobs(t *testing.T) {
	zero, one := 0, 1
	res := &runner.Result{Jobs: []runner.JobResult{
		{Name: "a", Reason: "exit code 1", Exit: &one}, // its own exit: a failure (sched.Judge)
		{Name: "c", Cancelled: true},
		{Name: "b", NotStarted: true, NotTested: true},
		{Name: "g", Stop: runner.StopTimeout, StoppedBy: runner.StopTimeout}, // its timeout stopped it: not tested (design §4.8.5)
		{Name: "d", OK: true},
		// Its step exited 0, then idem could not hash its outputs: not tested, and listed as such beside a's failure.
		{Name: "e", Reason: "outputs not hashed", Exit: &zero, NotTested: true},
		// Its step exited 1 before idem failed: its own failure stands.
		{Name: "f", Reason: "exit code 1", Exit: &one, NotTested: true},
	}}
	order := []string{"a", "b", "c", "d", "e", "f", "g"}
	if got := Stopped(res, order); got != "not tested: g; not started: b; cancelled: c; not tested: e (idem failed)" {
		t.Errorf("%q", got)
	}
	if got := res.Failed(order); !reflect.DeepEqual(got, []string{"a", "f"}) {
		t.Errorf("failed %v", got)
	}
	if got := Stopped(&runner.Result{Jobs: []runner.JobResult{{Name: "a"}}}, order); got != "" {
		t.Errorf("%q", got)
	}
}
