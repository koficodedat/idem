package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
)

// logWorker is a worker with one job, lint, whose log it writes in steps the test lets through: it says where the log
// is, starts the job and writes the first line; then, one step at a time, it writes a second line and ends the job.
type logWorker struct {
	second, finish chan struct{}
	verdict        api.Verdict
}

func newLogWorker(v api.Verdict) *logWorker {
	return &logWorker{second: make(chan struct{}), finish: make(chan struct{}), verdict: v}
}

func (w *logWorker) Run(ctx context.Context, run api.Run, v core.View) api.Verdict {
	dir := filepath.Join(run.Repo.CommonDir, "idem", "logs", run.Sha, "20261208-140000-ab12")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return api.Verdict{Kind: api.VerdictError, Reason: "test", Detail: err.Error()}
	}
	v.(core.Logged).LogDir(dir)
	v.Started()
	log := filepath.Join(dir, "lint.log")
	_ = os.WriteFile(log, []byte("compiling\n"), 0o644)
	v.Progress("running 0/1 · lint started · 1s in")
	wait := func(ch chan struct{}) {
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}
	wait(w.second)
	f, _ := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString("\x1b[32mlinking\x1b[0m\n")
	f.Close()
	wait(w.finish)
	f, _ = os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString("last words")
	f.Close()
	v.Progress("running 1/1 · lint passed in 3s · 4s in")
	return w.verdict
}

func TestWatchStreamsTheEventsAndTheLiveLogOfTheRunningJob(t *testing.T) {
	w := newLogWorker(api.Verdict{Kind: api.VerdictPass, Detail: "ok"})
	r := newCmdRig(t, hubrig.Options{Worker: w})
	if code, out, errOut := r.run("submit", "--branch", "feature-x"); code != 0 {
		t.Fatalf("submit: %d %s%s", code, out, errOut)
	}
	var out lockedBuf
	done := make(chan int, 1)
	go func() { done <- r.runTo(&out, "watch") }()
	waitFor10s(t, func() bool { return strings.Contains(out.String(), "lint | compiling") })
	mustContain(t, out.String(), "idem: watching run r-", "idem: running 0/1 · lint started")
	close(w.second)
	waitFor10s(t, func() bool { return strings.Contains(out.String(), "lint | linking") })
	if strings.Contains(out.String(), "\x1b") {
		t.Errorf("terminal codes reached the output:\n%q", out.String())
	}
	select {
	case code := <-done:
		t.Fatalf("watch returned %d while the run was going:\n%s", code, &out)
	case <-time.After(100 * time.Millisecond):
	}
	close(w.finish)
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d, want 0\n%s", code, &out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch never ended")
	}
	// The end of the log, written just before the job ended, is not lost to the poll: it comes before the verdict.
	text := out.String()
	if i, j := strings.Index(text, "lint | last words"), strings.Index(text, "idem: passed "+r.sha7()); i < 0 || j < 0 || i > j {
		t.Errorf("the last log line is missing or after the verdict:\n%s", text)
	}
	if n := strings.Count(out.String(), "lint | compiling"); n != 1 {
		t.Errorf("the first log line was printed %d times:\n%s", n, &out)
	}
}

// lateWorker has one job over and one running when the watch joins.
type lateWorker struct{ finish chan struct{} }

func (w lateWorker) Run(ctx context.Context, run api.Run, v core.View) api.Verdict {
	dir := filepath.Join(run.Repo.CommonDir, "idem", "logs", run.Sha, "20261208-140000-ab12")
	_ = os.MkdirAll(dir, 0o755)
	v.(core.Logged).LogDir(dir)
	v.Started()
	_ = os.WriteFile(filepath.Join(dir, "lint.log"), []byte("old lint line\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "test.log"), []byte("test is running\n"), 0o644)
	v.Progress("running 0/2 · lint started · 1s in")
	v.Progress("running 1/2 · lint passed in 1s · 2s in")
	v.Progress("running 1/2 · test started · 2s in")
	select {
	case <-w.finish:
	case <-ctx.Done():
	}
	return api.Verdict{Kind: api.VerdictPass, Detail: "ok"}
}

// A watch that joins a run late shows the job that runs, not the logs of the jobs that were over.
func TestWatchJoiningLateSkipsTheLogsOfFinishedJobs(t *testing.T) {
	w := lateWorker{finish: make(chan struct{})}
	r := newCmdRig(t, hubrig.Options{Worker: w})
	r.run("submit", "--branch", "feature-x")
	waitFor10s(t, func() bool { return r.hub.Runs()[0].State == api.StateRunning })
	time.Sleep(100 * time.Millisecond) // the job lines are in the event log
	var out lockedBuf
	done := make(chan int, 1)
	go func() { done <- r.runTo(&out, "watch") }()
	waitFor10s(t, func() bool { return strings.Contains(out.String(), "test | test is running") })
	close(w.finish)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watch never ended")
	}
	if strings.Contains(out.String(), "old lint line") {
		t.Errorf("the log of a job that was over before the watch joined was shown:\n%s", &out)
	}
}

func TestWatchExitsLikeWait(t *testing.T) {
	cases := []struct {
		name string
		step hubtest.Step
		code int
		text string
	}{
		{"pass", hubtest.Pass("ok"), 0, "idem: passed"},
		{"failure", hubtest.Fail("failed: e2e"), 1, "idem: FAILED"},
		{"error", hubtest.Error("no image"), 3, "idem: not tested"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newCmdRig(t, hubrig.Options{})
			r.hub.Worker.On(r.repo.Head(), c.step)
			r.run("submit", "--branch", "feature-x")
			code, out, _ := r.run("watch", r.sha7())
			if code != c.code {
				t.Errorf("exit %d, want %d\n%s", code, c.code, out)
			}
			mustContain(t, out, c.text)
		})
	}
}

func TestWatchCancelledExits4(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	step, release := holdStep(api.VerdictPass, "ok")
	defer close(release)
	r.hub.Worker.On(r.repo.Head(), step)
	r.run("submit", "--branch", "feature-x")
	id := r.hub.Runs()[0].ID
	var out lockedBuf
	done := make(chan int, 1)
	go func() { done <- r.runTo(&out, "watch", id) }()
	waitFor10s(t, func() bool { return strings.Contains(out.String(), "jobs started") })
	if code, o, _ := r.run("hub", "cancel", id); code != 0 {
		t.Fatalf("cancel: %d %s", code, o)
	}
	select {
	case code := <-done:
		if code != 4 {
			t.Errorf("exit %d, want 4\n%s", code, &out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch never ended")
	}
}

// Without an argument the newest run of the repo is watched, not the run of HEAD.
func TestWatchWithNoArgumentTakesTheNewestRunOfTheRepo(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	first := r.repo.Head()
	r.run("submit", "--branch", "feature-x")
	r.hub.Clock.Advance(time.Minute)
	r.repo.Commit(map[string]string{"x": "1"})
	r.run("submit", "--branch", "feature-y")
	var newest string
	for _, run := range r.hub.Runs() {
		if run.Sha != first {
			newest = run.ID
		}
	}
	r.repo.Git("checkout", "-q", first) // HEAD is the first commit, and its run is not the newest
	code, out, _ := r.run("watch")
	if code != 0 || !strings.Contains(out, "watching run "+newest) {
		t.Errorf("exit %d, want the newest run %s:\n%s", code, newest, out)
	}
}

func TestWatchWithNoRunSaysSo(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	code, _, errOut := r.run("watch")
	if code != 2 || !strings.Contains(errOut, "no run") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

func TestWatchWithNoHubSaysSo(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Stop()
	code, _, errOut := r.run("watch")
	if code != 2 || !strings.Contains(errOut, "hub") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

// Ctrl-C ends the watch and leaves the run alone.
func TestInterruptingAWatchLeavesTheRunGoing(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	step, release := holdStep(api.VerdictPass, "ok")
	defer close(release)
	r.hub.Worker.On(r.repo.Head(), step)
	r.run("submit", "--branch", "feature-x")
	run := r.hub.Runs()[0]
	c, err := connectHub(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, interrupt := context.WithCancel(context.Background())
	var out lockedBuf
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	done := make(chan error, 1)
	go func() { done <- watchFor(ctx, cmd, c, run, "") }()
	waitFor10s(t, func() bool { return strings.Contains(out.String(), "jobs started") })
	interrupt()
	select {
	case err := <-done:
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != exitInterrupted {
			t.Errorf("err %v, want exit %d", err, exitInterrupted)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not stop")
	}
	mustContain(t, out.String(), "the run goes on")
	if o := r.hub.Runs()[0].Outcome; o != api.OutcomeNone {
		t.Errorf("an interrupted watch ended the run: %q", o)
	}
}
