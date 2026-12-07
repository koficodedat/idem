package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/sched"
)

// fakeDockerScript stands in for docker on linux/arm64 with the gate image present. The container of job "boot"
// never starts: docker refuses the run with the --cpus error idem 0.3.0 hit (exit 125), and no container exists.
// The container of job "step" starts, and its step exits 127.
const fakeDockerScript = `#!/bin/sh
case "$1" in
  version) echo linux/arm64 ;;
  exec) echo "default dev idem0" ;;
  run)
    case "$*" in
      *--detach*) ;;
      *-boot-[0-9]*) echo 'invalid argument "1.5087000000000002" for "--cpus" flag: value is too precise' >&2
        echo "See 'docker run --help'." >&2; exit 125 ;;
      *-step-[0-9]*) echo "sh: nosuch: not found" >&2; exit 127 ;;
    esac ;;
  inspect)
    case "$*" in
      *-step-[0-9]*) echo "exited 127" ;;
      *-boot-[0-9]*) echo "Error: No such object" >&2; exit 1 ;;
    esac ;;
esac
exit 0
`

// withFakeDocker puts fakeDockerScript first on the env's PATH, and turns the scheduler off whatever this machine's
// user config says (in the directory idemRun uses, so the hooks read it too).
func withFakeDocker(t *testing.T, e *env) {
	t.Helper()
	withDockerScript(t, e, fakeDockerScript)
}

// withDockerScript is withFakeDocker with script as docker.
func withDockerScript(t *testing.T, e *env, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(filepath.Dir(e.work), "config")
	os.MkdirAll(filepath.Join(cfg, "idem"), 0o755)
	os.WriteFile(filepath.Join(cfg, "idem", "config.yml"), []byte(schedulerOff), 0o644)
	for i, v := range e.vars {
		if p, ok := strings.CutPrefix(v, "PATH="); ok {
			e.vars[i] = "PATH=" + dir + ":" + p
		}
	}
	e.vars = append(e.vars, "XDG_CONFIG_HOME="+cfg)
}

const schedulerOff = "scheduler: off\n"

func (e *env) useJobs(jobs string) {
	e.t.Helper()
	cfg := "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: " + fakeDigest + "\n  platforms: {linux/arm64: " + fakeDigest + "}\njobs:\n" + jobs
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(cfg), 0o644)
	e.mustGit("commit", "-q", "-am", "jobs")
	e.mustGit("push", "-q", "--no-verify", "origin", "main") // GitHub has the commit: a failure would be posted
}

// A run whose job's container Docker could not start, with no job failing by itself, is not tested: exit 2, no
// failure status, no run or pass record, and the message says what Docker said (design §7.1).
func TestDockerStartFailureIsNotTested(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	withFakeDocker(t, e)
	e.useJobs("  boot: {steps: [{run: 'true'}]}\n")
	sha := e.mustGit("rev-parse", "HEAD")

	code, out := e.idemRun(schedulerOff)
	if code != 2 {
		t.Fatalf("idem run exited %d, want 2\n%s", code, out)
	}
	for _, want := range []string{"not tested: boot", "docker could not start the container (exit 125)", "value is too precise"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FAILED") || strings.Contains(out, "docker run failed") {
		t.Errorf("a job that never started reads as failed:\n%s", out)
	}

	// The pre-push hook of a sha GitHub already has: the same, and the push is cancelled.
	pushOut, err := e.git("push", "origin", "main:other")
	if err == nil || !strings.Contains(pushOut, "not tested: boot") {
		t.Errorf("push: %v\n%s", err, pushOut)
	}
	if gh.count() != 0 {
		t.Errorf("posted %v for a run that tested nothing", gh.posts)
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 0 {
		t.Errorf("run records written: %+v", runs)
	}
	if p := e.store().ReadPass(sha); p != nil {
		t.Errorf("pass record written: %+v", p)
	}
}

// An idem error after the steps exited 0 (outputs it could not hash) is not tested in every mode, also with the
// scheduler off: exit 2, nothing posted, no run or pass record (sched.Judge, design §7.1).
func TestOutputsNotHashedIsNotTested(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	withDockerScript(t, e, strings.Replace(fakeDockerScript, "    case \"$*\" in\n      *--detach*) ;;",
		"    case \"$*\" in\n      *--detach*) ;;\n      *-build-outputs*) echo 'no such file' >&2; exit 1 ;;", 1))
	e.useJobs("  build: {outputs: [dist/], steps: [{run: 'true'}]}\n")
	sha := e.mustGit("rev-parse", "HEAD")

	code, out := e.idemRun(schedulerOff)
	if code != 2 || !strings.Contains(out, "not tested: build") || !strings.Contains(out, "hashing outputs failed") {
		t.Fatalf("idem run exited %d, want 2 and not tested: build\n%s", code, out)
	}
	if gh.count() != 0 {
		t.Errorf("posted %v for a run that tested nothing", gh.posts)
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 0 {
		t.Errorf("run records written: %+v", runs)
	}
}

// A step that exits 127 in a container that started is the job's own failure, posted as before, even beside a job
// whose container never started; only the failed job is named.
func TestStepExit127BesideAStartFailureIsAFailure(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	withFakeDocker(t, e)
	e.useJobs("  boot: {steps: [{run: 'true'}]}\n  step: {steps: [{run: nosuch}]}\n")
	sha := e.mustGit("rev-parse", "HEAD")

	code, out := e.idemRun(schedulerOff)
	if code != 1 || !strings.Contains(out, "FAILED") || !strings.Contains(out, "not started: boot") {
		t.Fatalf("idem run exited %d, want 1, FAILED and boot not started\n%s", code, out)
	}
	if gh.count() != 1 || gh.posts[0]["state"] != "failure" || !strings.HasSuffix(gh.posts[0]["description"], "failed: step") {
		t.Errorf("posts %v, want one failure naming only step", gh.posts)
	}
	runs, _ := e.store().Runs(sha)
	if len(runs) != 1 || runs[0].OK || strings.Join(runs[0].Failed, ",") != "step" || strings.Join(runs[0].NotStarted, ",") != "boot" {
		t.Errorf("run records %+v", runs)
	}
}

// The lines a real run writes replay (design §4.8.9, Review Focus 1). Each job line records its facts and its lane, and
// its outcome is Judge of those facts; the run line's outcome is the fold of its jobs: step's own exit 127 fails the
// run beside boot, whose container never started (not tested), and lint, which passed.
func TestRunLinesReplay(t *testing.T) {
	e := setupEnv(t, nil, true)
	e.useJobs("  boot: {steps: [{run: 'true'}]}\n  step: {steps: [{run: nosuch}]}\n  lint: {steps: [{run: 'true'}]}\n")
	head := e.mustGit("rev-parse", "HEAD")
	bin := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(bin, []byte(fakeDockerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(filepath.Dir(e.work), "config")
	_ = os.MkdirAll(filepath.Join(cfgDir, "idem"), 0o755)
	if err := os.WriteFile(filepath.Join(cfgDir, "idem", "config.yml"), []byte("scheduler: observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_STATE_HOME", filepath.Dir(e.stateDir()))
	var out strings.Builder
	a, err := Open(e.work, &out)
	if err != nil {
		t.Fatal(err)
	}
	a.Docker.Bin = bin
	a.sample = func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, Host: sched.Pool{CPU: 1, Mem: 4 << 30}}, nil
	}
	res, err := a.Run(context.Background(), RunOptions{Sha: head, Parallel: 1})
	if err != nil || res.Run.OK {
		t.Fatalf("err %v, run %+v: want a failed run\n%s", err, res.Run, out.String())
	}
	ls, _ := metrics.Read(filepath.Join(e.stateDir(), "metrics"), time.Now().Add(-time.Hour))
	want := map[string]string{"boot": sched.OutcomeNotTested, "step": sched.OutcomeGate, "lint": sched.OutcomePass, "": sched.OutcomeGate}
	judged := map[string]sched.Verdict{"boot": sched.VerdictNotTested, "step": sched.VerdictFailure, "lint": sched.VerdictPass}
	seen := map[string]bool{}
	for _, l := range ls {
		seen[l.Job] = true
		if l.Outcome != want[l.Job] {
			t.Errorf("%s %s line: outcome %q, want %q", l.Kind, l.Job, l.Outcome, want[l.Job])
		}
		if l.Kind != metrics.KindJob {
			continue
		}
		if got := sched.Judge(load.FactsFromLine(l)); got != judged[l.Job] || l.Lane == "" || l.Mode != "observe" {
			t.Errorf("%s line: judged %s, want %s; lane %q, mode %q", l.Job, got, judged[l.Job], l.Lane, l.Mode)
		}
	}
	if len(seen) != len(want) {
		t.Errorf("lines for %v, want %v", seen, want)
	}
	for _, l := range ls {
		switch l.Job {
		case "boot":
			if !l.CouldNotStart || !l.NotStarted || l.Exit != nil {
				t.Errorf("boot line %+v: want could not start, no exit", l)
			}
		case "step":
			if l.Exit == nil || *l.Exit != 127 || l.Net {
				t.Errorf("step line %+v: want exit 127, network off", l)
			}
		}
	}
}

// A not-tested run still writes its run line, as a refusal does, so `idem report` counts it: not started jobs and
// its own class, never a gate failure (design §4.8.9).
func TestNotTestedRunWritesItsRunLine(t *testing.T) {
	e := setupEnv(t, nil, true)
	e.useJobs("  boot: {steps: [{run: 'true'}]}\n")
	head := e.mustGit("rev-parse", "HEAD")
	bin := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(bin, []byte(fakeDockerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(filepath.Dir(e.work), "config")
	_ = os.MkdirAll(filepath.Join(cfgDir, "idem"), 0o755)
	if err := os.WriteFile(filepath.Join(cfgDir, "idem", "config.yml"), []byte("scheduler: observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_STATE_HOME", filepath.Dir(e.stateDir()))
	var out strings.Builder
	a, err := Open(e.work, &out)
	if err != nil {
		t.Fatal(err)
	}
	a.Docker.Bin = bin
	a.sample = func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, Host: sched.Pool{CPU: 1, Mem: 4 << 30}}, nil
	}
	if _, err := a.Run(context.Background(), RunOptions{Sha: head, Parallel: 1}); !runner.IsNotTested(err) {
		t.Fatalf("err %v, want not tested\n%s", err, out.String())
	}
	ls, _ := metrics.Read(filepath.Join(e.stateDir(), "metrics"), time.Now().Add(-time.Hour))
	var run *metrics.Line
	for i := range ls {
		if ls[i].Kind == metrics.KindRun {
			run = &ls[i]
		}
	}
	if run == nil || run.Outcome != sched.OutcomeNotTested || run.JobsTotal != 1 || run.JobsNotStarted != 1 || run.JobsPassed != 0 {
		t.Errorf("run line %+v", run)
	}
}
