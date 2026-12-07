package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

// slowDockerScript stands in for docker on linux/arm64 with the gate image present. The container of job "hang" runs
// until idem kills a container (`docker kill` leaves a mark next to the script), then exits 137, as a killed container
// does. The container of job "bad" exits 3 by itself. Any other container exits 0. Copying job "copy"'s artifacts out
// takes 2 s. A file "started" next to the script says a hang container is running.
const slowDockerScript = `#!/bin/sh
here=$(dirname "$0")
case "$1" in
  version) echo linux/arm64 ;;
  exec) echo "default dev idem0" ;;
  kill) touch "$here/killed" ;;
  cp) case "$2" in *-copy-[0-9]*:*) sleep 2 ;; esac ;;
  run)
    case "$*" in
      *--detach*) ;;
      *-hang-[0-9]*) touch "$here/started"
        while [ ! -e "$here/killed" ]; do sleep 0.05; done; exit 137 ;;
      *-bad-[0-9]*) echo "assertion failed" ; exit 3 ;;
    esac ;;
  inspect)
    case "$*" in
      *OOMKilled*) echo false ;;
      *-hang-[0-9]*) echo "exited 137" ;;
      *-bad-[0-9]*) echo "exited 3" ;;
    esac ;;
esac
exit 0
`

// slowEnv is an env whose docker is slowDockerScript and whose user config is userConfig. It returns the directory
// that holds the fake docker.
func slowEnv(t *testing.T, gh *fakeGitHub, userConfig, jobs string) (*env, string) {
	t.Helper()
	e := setupEnv(t, gh, true)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(slowDockerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(filepath.Dir(e.work), "config")
	_ = os.MkdirAll(filepath.Join(cfg, "idem"), 0o755)
	if err := os.WriteFile(filepath.Join(cfg, "idem", "config.yml"), []byte(userConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	for i, v := range e.vars {
		if p, ok := strings.CutPrefix(v, "PATH="); ok {
			e.vars[i] = "PATH=" + dir + ":" + p
		}
	}
	e.vars = append(e.vars, "XDG_CONFIG_HOME="+cfg)
	e.useJobs(jobs)
	return e, dir
}

// openIn opens an App on e in this process, with e's state and config directories and a fake machine reading.
func (e *env) openIn(t *testing.T, dockerDir string, out *strings.Builder) *App {
	t.Helper()
	for _, v := range e.vars {
		if d, ok := strings.CutPrefix(v, "XDG_CONFIG_HOME="); ok {
			t.Setenv("XDG_CONFIG_HOME", d)
		}
	}
	t.Setenv("XDG_STATE_HOME", filepath.Dir(e.stateDir()))
	a, err := Open(e.work, out)
	if err != nil {
		t.Fatal(err)
	}
	a.Docker.Bin = filepath.Join(dockerDir, "docker")
	a.sample = func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, Host: sched.Pool{CPU: 1, Mem: 4 << 30}}, nil
	}
	return a
}

// appeared polls until path exists and reports whether it did within 20 s. Safe off the test's goroutine.
func appeared(path string) bool {
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitFor is appeared that fails the test when path never appears. Call it on the test's goroutine only.
func waitFor(t *testing.T, path string) {
	t.Helper()
	if !appeared(path) {
		t.Fatalf("%s never appeared", path)
	}
}

// An interrupted run (Ctrl-C, SIGTERM, SIGHUP: the caller's context ends) tested nothing: it writes no run record,
// so it never blocks `idem attest` for the sha, and writes no pass record (design §7.1).
func TestInterruptedRunWritesNoRecord(t *testing.T) {
	for _, mode := range []string{"scheduler: off\n", "scheduler: observe\n"} {
		t.Run(strings.TrimSpace(mode), func(t *testing.T) {
			e, dir := slowEnv(t, nil, mode, "  hang: {steps: [{run: 'true'}]}\n")
			sha := e.mustGit("rev-parse", "HEAD")
			var out strings.Builder
			a := e.openIn(t, dir, &out)
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				defer cancel() // whatever happens: the run must end
				if !appeared(filepath.Join(dir, "started")) {
					t.Errorf("the hang job never started")
				}
			}()
			_, err := a.Run(ctx, RunOptions{Sha: sha, Parallel: 1})
			if err == nil {
				t.Fatalf("an interrupted run returned no error\n%s", out.String())
			}
			if runs, _ := e.store().Runs(sha); len(runs) != 0 {
				t.Errorf("an interrupted run wrote run records: %+v", runs)
			}
			if p := e.store().ReadPass(sha); p != nil {
				t.Errorf("pass record written: %+v", p)
			}
		})
	}
}

// The same through the real binary: SIGTERM to `idem run` ends it with exit 2, nothing recorded or posted.
func TestSIGTERMToIdemRunIsNotTested(t *testing.T) {
	gh := newFakeGitHub(t)
	e, dir := slowEnv(t, gh, "scheduler: observe\n", "  hang: {steps: [{run: 'true'}]}\n")
	sha := e.mustGit("rev-parse", "HEAD")
	cmd := exec.Command(idemBin, "run")
	var out strings.Builder
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = e.work, append(os.Environ(), e.vars...), &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// When the test stops early: end the hang container's loop, then kill and reap idem.
		_ = os.WriteFile(filepath.Join(dir, "killed"), nil, 0o644)
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	waitFor(t, filepath.Join(dir, "started"))
	_ = cmd.Process.Signal(syscall.SIGTERM)
	err := cmd.Wait()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	if code != 2 || !strings.Contains(out.String(), "interrupted") {
		t.Errorf("exit %d, want 2 and the word interrupted:\n%s", code, out.String())
	}
	if gh.count() != 0 {
		t.Errorf("posted %v for an interrupted run", gh.posts)
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 0 {
		t.Errorf("run records written: %+v", runs)
	}
}

// idemHook runs `idem hook pre-push origin` for a push of sha to refs/heads/<to>, as git would, and returns its exit
// code and output.
func (e *env) idemHook(sha, to string) (int, string) {
	e.t.Helper()
	cmd := exec.Command(idemBin, "hook", "pre-push", "origin", "https://github.com/o/r.git")
	cmd.Dir, cmd.Env = e.work, append(os.Environ(), e.vars...)
	cmd.Stdin = strings.NewReader("refs/heads/main " + sha + " refs/heads/" + to + " " + strings.Repeat("0", 40) + "\n")
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return code, string(out)
}

// metricsRun is the last run line of e's metrics log.
func (e *env) metricsRun() *metrics.Line {
	e.t.Helper()
	ls, _ := metrics.Read(filepath.Join(e.stateDir(), "metrics"), time.Now().Add(-time.Hour))
	var run *metrics.Line
	for i := range ls {
		if ls[i].Kind == metrics.KindRun {
			run = &ls[i]
		}
	}
	return run
}

const hangHint = "if it stops on a quiet machine too, it may be hung: see its log"

// Design §7.1: a job its own timeout stopped is not tested. `idem run` and the pre-push hook exit 3 and name the job
// and the machine; nothing is posted (the sha is on GitHub, so a failure would be) and no run or pass record is
// written; the metrics log has a not-tested run line with the stop. Observe here: the binary reads the real machine,
// which the fake docker cannot size for enforce's admission; the runner's tests cover enforce.
func TestJobTimeoutIsNotTestedThroughRunAndHook(t *testing.T) {
	for _, mode := range []string{"scheduler: observe\n"} {
		t.Run(strings.TrimSpace(mode), func(t *testing.T) {
			gh := newFakeGitHub(t)
			e, dir := slowEnv(t, gh, mode, "  hang: {timeout: 1s, steps: [{run: 'true'}]}\n")
			sha := e.mustGit("rev-parse", "HEAD")

			code, out := e.idemRun(mode)
			if code != 3 || !strings.Contains(out, "not tested: too slow on this machine: hang reached its 1s timeout, ran 1") || !strings.Contains(out, "nothing was recorded or posted") {
				t.Fatalf("idem run exited %d, want 3 and the job named:\n%s", code, out)
			}
			if strings.Contains(out, "FAILED") {
				t.Errorf("a job its timeout stopped reads as failed:\n%s", out)
			}
			// It may be hung: the output says so and keeps the job's log path.
			if !strings.Contains(out, hangHint) || !strings.Contains(out, "log: ") {
				t.Errorf("no hang hint or log path:\n%s", out)
			}
			if run := e.metricsRun(); run == nil || run.Outcome != sched.OutcomeNotTested || run.Stop != "timeout" {
				t.Errorf("run line %+v", run)
			}

			_ = os.Remove(filepath.Join(dir, "killed"))
			code, out = e.idemHook(sha, "other")
			if code != 3 || !strings.Contains(out, "too slow on this machine") || !strings.Contains(out, "the push is cancelled") || !strings.Contains(out, hangHint) {
				t.Errorf("pre-push exited %d, want 3:\n%s", code, out)
			}
			_ = os.Remove(filepath.Join(dir, "killed"))
			if pushOut, err := e.git("push", "origin", "main:other"); err == nil || !strings.Contains(pushOut, "too slow on this machine") {
				t.Errorf("git push: %v\n%s", err, pushOut)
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
		})
	}
}

// limits.run ending the run is not tested too, with its own stop.
func TestRunDeadlineIsNotTested(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(slowDockerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, v := range e.vars {
		if p, ok := strings.CutPrefix(v, "PATH="); ok {
			e.vars[i] = "PATH=" + dir + ":" + p
		}
	}
	cfg := "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: " + fakeDigest + "\n  platforms: {linux/arm64: " + fakeDigest + "}\nlimits: {run: 1s}\njobs:\n  hang: {steps: [{run: 'true'}]}\n"
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(cfg), 0o644)
	e.mustGit("commit", "-q", "-am", "deadline")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	sha := e.mustGit("rev-parse", "HEAD")

	code, out := e.idemRun("scheduler: observe\n")
	if code != 3 || !strings.Contains(out, "not tested: out of push time (limits.run 1s): hang ran ") || strings.Contains(out, "too slow") {
		t.Fatalf("idem run exited %d, want 3:\n%s", code, out)
	}
	if gh.count() != 0 {
		t.Errorf("posted %v", gh.posts)
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 0 {
		t.Errorf("run records written: %+v", runs)
	}
	if run := e.metricsRun(); run == nil || run.Outcome != sched.OutcomeNotTested || run.Stop != "run-deadline" {
		t.Errorf("run line %+v", run)
	}
}

// A job that fails by itself beside one its timeout stopped makes an ordinary failed run: exit 1, the failure posted
// naming only that job, the run record listing the stopped one apart, and the last line saying it was not tested
// (design §4.8.5).
func TestRealFailureBesideATimeoutIsPosted(t *testing.T) {
	gh := newFakeGitHub(t)
	e, _ := slowEnv(t, gh, "scheduler: observe\n", "  hang: {timeout: 1s, steps: [{run: 'true'}]}\n  bad: {steps: [{run: 'true'}]}\n")
	sha := e.mustGit("rev-parse", "HEAD")

	code, out := e.idemRun("scheduler: observe\n")
	if code != 1 || !strings.Contains(out, "FAILED") || !strings.Contains(out, "; not tested: hang") || strings.Contains(out, "too slow, not tested") {
		t.Fatalf("idem run exited %d, want 1:\n%s", code, out)
	}
	if gh.count() != 1 || gh.posts[0]["state"] != "failure" || !strings.HasSuffix(gh.posts[0]["description"], "failed: bad") {
		t.Errorf("posts %v, want one failure naming only bad", gh.posts)
	}
	runs, _ := e.store().Runs(sha)
	if len(runs) != 1 || runs[0].OK || strings.Join(runs[0].Failed, ",") != "bad" || strings.Join(runs[0].Slow, ",") != "hang" {
		t.Errorf("run records %+v", runs)
	}
}

// With the scheduler off a job its timeout stopped is a failure, as before.
func TestJobTimeoutWithTheSchedulerOffIsAFailure(t *testing.T) {
	gh := newFakeGitHub(t)
	e, _ := slowEnv(t, gh, schedulerOff, "  hang: {timeout: 1s, steps: [{run: 'true'}]}\n")
	sha := e.mustGit("rev-parse", "HEAD")
	code, out := e.idemRun(schedulerOff)
	if code != 1 || !strings.Contains(out, "FAILED") {
		t.Fatalf("idem run exited %d, want 1:\n%s", code, out)
	}
	if gh.count() != 1 || gh.posts[0]["state"] != "failure" || !strings.HasSuffix(gh.posts[0]["description"], "failed: hang") {
		t.Errorf("posts %v", gh.posts)
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 1 || runs[0].OK {
		t.Errorf("run records %+v", runs)
	}
}

// useRunLimit commits jobs with limits.run 1s (and limits.queue 5s) and pushes them, so GitHub has the commit.
func (e *env) useRunLimit(jobs string) string {
	e.t.Helper()
	cfg := "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: " + fakeDigest + "\n  platforms: {linux/arm64: " + fakeDigest + "}\nlimits: {run: 1s, queue: 5s}\njobs:\n" + jobs
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(cfg), 0o644)
	e.mustGit("commit", "-q", "-am", "run limit")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	return e.mustGit("rev-parse", "HEAD")
}

// Design §4.8.5: a wait for an exclusive lock counts against limits.run in every mode; in enforce since 0.4, when the
// clock stopped pausing while every job waited. When the run reaches it while the only job still waits for the lock,
// no job worked or failed: not tested, exit 3 from `idem run` and the pre-push hook, nothing posted or recorded
// (design §7.1). The message says how long the job waited, for which lock and who held it. Before 0.4 an enforce run
// waited out limits.queue (5s here) and was refused as machine busy.
func TestEnforceClockCountsWaits(t *testing.T) {
	for _, mode := range []string{"scheduler: observe\n", "scheduler: enforce\n"} {
		t.Run(strings.TrimSpace(mode), func(t *testing.T) {
			gh := newFakeGitHub(t)
			e, _ := slowEnv(t, gh, mode, "  a: {steps: [{run: 'true'}]}\n")
			sha := e.useRunLimit("  locked: {exclusive: shared, steps: [{run: 'true'}]}\n")
			rel, err := lock.Acquire(context.Background(), filepath.Join(e.stateDir(), "locks"), "shared",
				lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef"}, func(lock.Holder) bool { return true }, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer rel()

			want := regexp.MustCompile(`not tested: out of push time \(limits\.run 1s\): locked waited [0-9.]+m?s for the shared lock, held by gamma @ deadbee, and never started`)
			code, out := e.idemRun(mode)
			if code != 3 || !want.MatchString(out) || strings.Contains(out, hangHint) || strings.Contains(out, "machine busy") {
				t.Fatalf("idem run exited %d, want 3:\n%s", code, out)
			}
			if run := e.metricsRun(); run == nil || run.Outcome != sched.OutcomeNotTested || run.Stop != "run-deadline" {
				t.Errorf("run line %+v", run)
			}
			code, out = e.idemHook(sha, "other")
			if code != 3 || !want.MatchString(out) || !strings.Contains(out, "the push is cancelled") {
				t.Errorf("pre-push exited %d, want 3:\n%s", code, out)
			}
			if gh.count() != 0 {
				t.Errorf("posted %v", gh.posts)
			}
			if runs, _ := e.store().Runs(sha); len(runs) != 0 {
				t.Errorf("run records written: %+v", runs)
			}
		})
	}
}

// inProcess sets e's environment (the fake GitHub, its token, git's config, the fake docker's PATH) in this process,
// and opens an App on it whose machine reading has room in both pools, so enforce admits container jobs.
func (e *env) inProcess(t *testing.T, dockerDir string, out *strings.Builder) *App {
	t.Helper()
	for _, v := range e.vars {
		if k, val, ok := strings.Cut(v, "="); ok {
			t.Setenv(k, val)
		}
	}
	a := e.openIn(t, dockerDir, out)
	a.sample = func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, Host: sched.Pool{CPU: 1, Mem: 4 << 30},
			VMCap: sched.Pool{CPU: 12, Mem: 16 << 30}, MemPressure: 2}, nil
	}
	return a
}

// When the run deadline ends a run in which a job failed by itself, the pre-push hook's last line says FAILED (an
// agent reading it must not take a failure for a time problem), with the deadline after it, and the failure posted
// names only the failed job: the one still waiting for its lock never started.
func TestFailureBesideAWaitAtTheDeadlineSaysFailed(t *testing.T) {
	gh := newFakeGitHub(t)
	e, dir := slowEnv(t, gh, "scheduler: enforce\n", "  a: {steps: [{run: 'true'}]}\n")
	sha := e.useRunLimit("  bad: {steps: [{run: 'true'}]}\n  locked: {exclusive: shared, steps: [{run: 'true'}]}\n")
	rel, err := lock.Acquire(context.Background(), filepath.Join(e.stateDir(), "locks"), "shared",
		lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef"}, func(lock.Holder) bool { return true }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	var out strings.Builder
	a := e.inProcess(t, dir, &out)
	code := a.PrePush(context.Background(), "origin",
		strings.NewReader("refs/heads/main "+sha+" refs/heads/other "+strings.Repeat("0", 40)+"\n"))
	text := out.String()
	if code != 1 || !regexp.MustCompile(`idem: FAILED in [0-9.]+m?s \(run exceeded 1s\); not started: locked; the push is cancelled`).MatchString(text) {
		t.Fatalf("pre-push exited %d, want 1 and FAILED in its last line:\n%s", code, text)
	}
	if gh.count() != 1 || gh.posts[0]["state"] != "failure" || !strings.HasSuffix(gh.posts[0]["description"], "failed: bad") {
		t.Errorf("posts %v, want one failure naming only bad", gh.posts)
	}
}

// `idem run` ends the same way: after a failure beside the run deadline its last line says FAILED, then the deadline.
// In observe, so the failing job starts at once (an enforce admission reads the real machine here).
func TestRunFailureBesideTheDeadlineEndsFailed(t *testing.T) {
	e, _ := slowEnv(t, newFakeGitHub(t), "scheduler: observe\n", "  a: {steps: [{run: 'true'}]}\n")
	e.useRunLimit("  bad: {steps: [{run: 'true'}]}\n  locked: {exclusive: shared, steps: [{run: 'true'}]}\n")
	rel, err := lock.Acquire(context.Background(), filepath.Join(e.stateDir(), "locks"), "shared",
		lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef"}, func(lock.Holder) bool { return true }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	code, out := e.idemRun("scheduler: observe\n")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if last := lines[len(lines)-1]; code != 1 || last != "idem: FAILED (run exceeded 1s)" {
		t.Fatalf("idem run exited %d, last line %q, want 1 and FAILED:\n%s", code, last, out)
	}
}

// When limits.run falls while idem copies the artifacts of a job whose steps passed, and the copy succeeds, every job
// passed: in observe the run passes and posts success; with the scheduler off it fails as before. enforce, on the
// same wall clock since 0.4, passes too (run in this process, where the machine reading can be given).
func TestRunDeadlineDuringAnArtifactCopyInEnforce(t *testing.T) {
	e, dir := slowEnv(t, nil, "scheduler: enforce\n", "  a: {steps: [{run: 'true'}]}\n")
	sha := e.useRunLimit("  copy: {artifacts: [out/], steps: [{run: 'true'}]}\n")
	var out strings.Builder
	a := e.inProcess(t, dir, &out)
	if _, err := a.Run(context.Background(), RunOptions{Sha: sha, Parallel: 1}); err != nil {
		t.Fatalf("enforce: %v\n%s", err, out.String())
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 1 || !runs[0].OK {
		t.Errorf("run records %+v", runs)
	}
}

// When limits.run falls while idem copies the artifacts of a job whose steps passed, and the copy succeeds, every job
// passed: in observe the run passes and posts success; with the scheduler off it fails as before.
func TestRunDeadlineDuringAnArtifactCopy(t *testing.T) {
	for _, c := range []struct {
		mode  string
		code  int
		state string
	}{
		{"scheduler: observe\n", 0, "success"},
		{schedulerOff, 1, "failure"},
	} {
		t.Run(strings.TrimSpace(c.mode), func(t *testing.T) {
			gh := newFakeGitHub(t)
			e, _ := slowEnv(t, gh, c.mode, "  a: {steps: [{run: 'true'}]}\n")
			sha := e.useRunLimit("  copy: {artifacts: [out/], steps: [{run: 'true'}]}\n")
			code, out := e.idemRun(c.mode)
			if code != c.code {
				t.Fatalf("idem run exited %d, want %d:\n%s", code, c.code, out)
			}
			if gh.count() != 1 || gh.posts[0]["state"] != c.state {
				t.Errorf("posts %v, want one %s", gh.posts, c.state)
			}
			if runs, _ := e.store().Runs(sha); len(runs) != 1 || runs[0].OK != (c.code == 0) {
				t.Errorf("run records %+v", runs)
			}
		})
	}
}
