package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/server"
	"github.com/koficodedat/idem/internal/hub/store"
)

// A server shutdown that ran out of its 2 s grace is clients still connected, not the drain's 30 minutes running out.
func TestShutdownNoteSaysWhatHappened(t *testing.T) {
	got := shutdownNote(context.DeadlineExceeded)
	if strings.Contains(got, "deadline") || !strings.Contains(got, "clients still connected after 2s") {
		t.Errorf("note %q", got)
	}
	if got := shutdownNote(errors.New("boom")); got != "shutdown: boom" {
		t.Errorf("note %q", got)
	}
}

func TestARunGoesThroughTheWholeHub(t *testing.T) {
	h := newHub(t)
	h.start()
	hello, err := h.client().Hello(context.Background())
	if err != nil || hello.Hello.Version != "0.5.0" || hello.Hello.PID != os.Getpid() {
		t.Fatalf("hello: %+v, %v", hello, err)
	}
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	got := h.runState(run.ID)
	if got.Outcome != api.OutcomePass {
		t.Errorf("outcome %q", got.Outcome)
	}
	if n, _, _ := h.pins.counts(); n != 1 {
		t.Errorf("pins accepted %d, want 1", n)
	}
	eventually(t, "the pin sweep", func() bool { _, s, _ := h.pins.counts(); return s > 0 })
	if _, _, rec := h.pins.counts(); rec != 1 {
		t.Errorf("pins reconciled %d times at start, want once", rec)
	}
}

func TestASecondHubExitsZeroNamingTheFirst(t *testing.T) {
	h := newHub(t)
	h.start()
	code, err := Run(context.Background(), h.o)
	var held *store.HeldError
	if !errors.As(err, &held) || held.PID != os.Getpid() {
		t.Fatalf("got %d, %v; want a HeldError for pid %d", code, err, os.Getpid())
	}
	if code != 0 {
		t.Errorf("a second hub exits 0, got %d", code)
	}
	if !strings.Contains(err.Error(), "already running (pid ") {
		t.Errorf("message %q", err)
	}
	// The first hub is untouched: its socket still answers.
	if _, err := h.client().Hello(context.Background()); err != nil {
		t.Errorf("the first hub stopped answering: %v", err)
	}
}

func TestSigtermStopsTheHubAndFreesTheLockAndSocket(t *testing.T) {
	h := newHub(t)
	h.start()
	h.cancel()
	r := h.wait(5 * time.Second)
	if r.code != 0 || r.err != nil {
		t.Fatalf("result %+v", r)
	}
	if _, err := os.Stat(filepath.Join(h.dir, server.SocketName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket file is still there: %v", err)
	}
	l, err := store.AcquireLock(h.dir)
	if err != nil {
		t.Fatalf("the lock was not released: %v", err)
	}
	l.Release()
}

func TestStartRemovesAStaleSocketOfACrashedHub(t *testing.T) {
	h := newHub(t)
	sock := filepath.Join(h.dir, server.SocketName)
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h.leaveStaleSocket(sock)
	h.start() // would fail to listen if the stale file stayed
}

func TestConfigSetsTheConcurrencyCap(t *testing.T) {
	h := newHub(t)
	h.o.Config.Concurrency = 1
	hold := make(chan struct{})
	h.worker.On(shaA, hubtest.Step{Hold: hold, Verdict: api.Verdict{Kind: api.VerdictPass, Detail: "ok"}})
	h.start()
	a := h.submit(shaA, "one")
	b := h.submit(shaB, "two")
	eventually(t, "a to run", func() bool { return h.runState(a.ID).State == api.StateRunning })
	time.Sleep(50 * time.Millisecond)
	if got := h.runState(b.ID).State; got != api.StateQueued {
		t.Errorf("b is %s; with a cap of 1 it must wait", got)
	}
	close(hold)
	eventually(t, "b to finish", func() bool { return h.runState(b.ID).State == api.StateDone })
}

func TestAWrongUserNeverGetsAnAnswer(t *testing.T) {
	h := newHub(t)
	h.o.PeerCheck = server.RequireUID(uint32(os.Getuid())+1, server.PeerUID) // the hub believes its owner is someone else
	h.start0()
	_, _, err := client.Connect(context.Background(), client.Options{Socket: filepath.Join(h.dir, server.SocketName), HelloTimeout: 500 * time.Millisecond})
	if err == nil {
		t.Fatal("a connection from the wrong uid must not get a hello")
	}
}

// start0 starts the daemon and waits for its socket file without speaking to it.
func (h *hub) start0() {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan result, 1)
	go func() {
		code, err := Run(ctx, h.o)
		h.done <- result{code, err}
	}()
	h.t.Cleanup(func() { cancel(); h.wait(10 * time.Second) })
	eventually(h.t, "the socket", func() bool {
		_, err := os.Stat(filepath.Join(h.dir, server.SocketName))
		return err == nil
	})
}

// ---- drain ----

// A SIGTERM lets the working runs finish, starts nothing new and refuses new submissions (plan 7.2).
func TestSigtermDrainsWorkingRunsAndStartsNoMore(t *testing.T) {
	h := newHub(t)
	h.o.Config.Concurrency = 1
	hold := make(chan struct{})
	h.worker.On(shaA, hubtest.Step{Hold: hold, Verdict: api.Verdict{Kind: api.VerdictPass, Detail: "ok"}})
	h.start()
	a := h.submit(shaA, "one")
	b := h.submit(shaB, "two")
	eventually(t, "a to run", func() bool { return h.runState(a.ID).State == api.StateRunning })
	h.cancel() // SIGTERM
	eventually(t, "draining", func() bool {
		_, err := h.client().Submit(context.Background(), api.SubmitRequest{RepoPath: "/w/alpha", Sha: strings.Repeat("c", 40), Ref: "refs/heads/x"})
		var se *client.StatusError
		return errors.As(err, &se) && se.Draining()
	})
	select {
	case r := <-h.done:
		t.Fatalf("the hub exited while a run was still working: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	close(hold)
	r := h.wait(5 * time.Second)
	if r.code != 0 || r.err != nil {
		t.Fatalf("result %+v\n%s", r, h.log)
	}
	// What is on disk: a ended, b was never started.
	runs := loadRuns(t, h.dir)
	if runs[a.ID].Outcome != api.OutcomePass {
		t.Errorf("a: %+v", runs[a.ID])
	}
	if runs[b.ID].State != api.StateQueued {
		t.Errorf("b must stay queued for the next hub, is %s", runs[b.ID].State)
	}
	if h.worker.CallsFor(shaB) != 0 {
		t.Error("the worker started a run while draining")
	}
}

func TestTheDrainEndsAtItsLimit(t *testing.T) {
	h := newHub(t)
	h.o.TermDrain = 150 * time.Millisecond
	h.worker.On(shaA, hubtest.Step{Hold: make(chan struct{})}) // never finishes
	h.start()
	a := h.submit(shaA, "one")
	eventually(t, "a to run", func() bool { return h.runState(a.ID).State == api.StateRunning })
	start := time.Now()
	h.cancel()
	r := h.wait(5 * time.Second)
	if r.code != 0 {
		t.Fatalf("result %+v", r)
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 3*time.Second {
		t.Errorf("drain took %v, want about 150ms", d)
	}
	if got := loadRuns(t, h.dir)[a.ID].State; got != api.StateRunning {
		t.Errorf("an interrupted run stays running on disk so the next hub requeues it; is %s", got)
	}
}

// slowCleanup is a worker that stops when told to, but needs a moment to remove what it made, as a run does with its
// containers. The hub must not exit before that is done, or the containers outlive it.
type slowCleanup struct {
	cleanup time.Duration
	started chan struct{}
	cleaned chan struct{}
}

func (w *slowCleanup) Run(ctx context.Context, _ api.Run, view core.View) api.Verdict {
	view.Started()
	close(w.started)
	<-ctx.Done()
	time.Sleep(w.cleanup)
	close(w.cleaned)
	return api.Verdict{Kind: api.VerdictError, Reason: "interrupted"}
}

func TestStopWaitsForAnInterruptedRunToCleanUp(t *testing.T) {
	h := newHub(t)
	h.o.TermDrain = 100 * time.Millisecond
	w := &slowCleanup{cleanup: 300 * time.Millisecond, started: make(chan struct{}), cleaned: make(chan struct{})}
	h.o.Worker = w
	h.start()
	h.submit(shaA, "one")
	<-w.started
	h.cancel()
	r := h.wait(5 * time.Second)
	if r.code != 0 || r.err != nil {
		t.Fatalf("result %+v\n%s", r, h.log)
	}
	select {
	case <-w.cleaned:
	default:
		t.Errorf("the hub exited before the interrupted run had cleaned up\n%s", h.log)
	}
}

func TestStopDoesNotWaitForeverForARunThatWillNotUnwind(t *testing.T) {
	h := newHub(t)
	h.o.TermDrain = 50 * time.Millisecond
	h.o.UnwindWait = 200 * time.Millisecond
	w := &slowCleanup{cleanup: time.Hour, started: make(chan struct{}), cleaned: make(chan struct{})}
	h.o.Worker = w
	h.start()
	h.submit(shaA, "one")
	<-w.started
	start := time.Now()
	h.cancel()
	r := h.wait(5 * time.Second)
	if r.code != 0 {
		t.Fatalf("result %+v", r)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the stop took %v, want about 250ms", d)
	}
}

// ---- self-update ----

func TestAReplacedBinaryDrainsAndExitsZero(t *testing.T) {
	h := newHub(t)
	hold := make(chan struct{})
	h.worker.On(shaA, hubtest.Step{Hold: hold, Verdict: api.Verdict{Kind: api.VerdictPass, Detail: "ok"}})
	h.o.BinaryStat = changing(1)
	h.o.SelfUpdateEvery = 20 * time.Millisecond
	h.o.UpdateDrain = 5 * time.Second
	h.start()
	a := h.submit(shaA, "one")
	eventually(t, "a to run", func() bool { return h.runState(a.ID).State == api.StateRunning })
	eventually(t, "the update drain to begin", func() bool { return strings.Contains(h.log.String(), "binary changed") })
	// Plan 7.2: during an update drain the hub still takes pushes and keeps them on disk; only starting stops.
	b := h.submit(shaB, "two")
	if b.State != api.StateQueued {
		t.Errorf("a run submitted during the update drain is %s, want queued", b.State)
	}
	select {
	case r := <-h.done:
		t.Fatalf("the hub left before the working run finished: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	close(hold)
	r := h.wait(5 * time.Second)
	if r.code != 0 || r.err != nil {
		t.Fatalf("result %+v", r)
	}
	runs := loadRuns(t, h.dir)
	if runs[a.ID].Outcome != api.OutcomePass {
		t.Errorf("the working run must finish before the exit; outcome %q", runs[a.ID].Outcome)
	}
	if runs[b.ID].State != api.StateQueued || h.worker.CallsFor(shaB) != 0 {
		t.Errorf("the run taken during the drain must wait on disk for the next hub, is %s", runs[b.ID].State)
	}
}

// A SIGTERM that arrives while the 30-minute update drain is running must not wait out that drain: it gets the
// short SIGTERM limit, and from then on new runs are refused.
func TestASigtermDuringTheUpdateDrainShortensIt(t *testing.T) {
	h := newHub(t)
	h.worker.On(shaA, hubtest.Step{Hold: make(chan struct{})}) // never finishes
	h.o.BinaryStat = changing(1)
	h.o.SelfUpdateEvery = 20 * time.Millisecond
	h.o.UpdateDrain = time.Hour
	h.o.TermDrain = 200 * time.Millisecond
	h.start()
	a := h.submit(shaA, "one")
	eventually(t, "a to run", func() bool { return h.runState(a.ID).State == api.StateRunning })
	eventually(t, "the update drain to begin", func() bool { return strings.Contains(h.log.String(), "binary changed") })
	h.cancel() // SIGTERM
	r := h.wait(5 * time.Second)
	if r.code != 0 || r.err != nil {
		t.Fatalf("result %+v\n%s", r, h.log)
	}
	mustContain(t, h.log.String(), "stop requested")
}

func TestTheUpdateDrainIsBounded(t *testing.T) {
	h := newHub(t)
	h.worker.On(shaA, hubtest.Step{Hold: make(chan struct{})})
	h.o.BinaryStat = changing(1)
	h.o.SelfUpdateEvery = 20 * time.Millisecond
	h.o.UpdateDrain = 200 * time.Millisecond
	h.start()
	h.submit(shaA, "one")
	r := h.wait(5 * time.Second)
	if r.code != 0 {
		t.Fatalf("result %+v", r)
	}
}

func TestAnIdleHubExitsAtOnceOnAChangedBinary(t *testing.T) {
	h := newHub(t)
	h.o.BinaryStat = changing(1)
	h.o.SelfUpdateEvery = 20 * time.Millisecond
	h.o.UpdateDrain = time.Minute
	h.start()
	start := time.Now()
	r := h.wait(5 * time.Second)
	if r.code != 0 || time.Since(start) > 3*time.Second {
		t.Fatalf("result %+v after %v", r, time.Since(start))
	}
}

// ---- watchdog ----

func TestAStuckLoopDumpsGoroutinesAndExitsTwo(t *testing.T) {
	h := newHub(t)
	exited := make(chan int, 4)
	h.o.Exit = func(c int) { exited <- c }
	h.o.Watchdog = 150 * time.Millisecond
	h.o.WatchdogEvery = 20 * time.Millisecond
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	h.o.OnPulse = func() { <-block } // the dispatch loop wedges
	h.start0()
	select {
	case c := <-exited:
		if c != 2 {
			t.Errorf("exit code %d, want 2", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the watchdog never tripped\n%s", h.log)
	}
	// The dump may still be written when the exit hook has run.
	eventually(t, "the dump", func() bool {
		s := h.log.String()
		return strings.Contains(s, "goroutine ") && strings.Contains(s, "watchdog")
	})
	mustContain(t, h.log.String(), "goroutine ", "watchdog")
}

// After a restart the first sweep may have a long history to go through. It reports progress as it works, so the
// watchdog does not take it for a wedged loop (the hub would restart for ever).
func TestALongSweepAndALongReconcileAreNotAStall(t *testing.T) {
	h := newHub(t)
	h.pins.slowFor = 500 * time.Millisecond
	exited := make(chan int, 4)
	h.o.Exit = func(c int) { exited <- c }
	h.o.Watchdog = 150 * time.Millisecond
	h.o.WatchdogEvery = 20 * time.Millisecond
	h.start()
	select {
	case c := <-exited:
		t.Fatalf("the watchdog tripped on slow but busy pin work (exit %d)\n%s", c, h.log)
	case <-time.After(1200 * time.Millisecond):
	}
	if _, sweeps, rec := h.pins.counts(); sweeps == 0 || rec != 1 {
		t.Errorf("sweeps %d, reconciles %d", sweeps, rec)
	}
}

// ---- retention ----

func oldDoneRun(id string, ended time.Time) api.Run {
	return api.Run{
		ID: id, Proto: api.Proto, Sha: shaA, Ref: "refs/heads/old", State: api.StateDone, Outcome: api.OutcomePass,
		Submitted: ended.Add(-time.Minute), Ended: ended, PinRef: "refs/idem/hub/" + id,
		Repo: api.RepoRef{CommonDir: "/w/alpha/.git", MainDir: "/w/alpha", Name: "alpha"},
	}
}

func seed(t *testing.T, dir string, runs ...api.Run) {
	t.Helper()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if err := st.Create(r); err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEvent(api.Event{RunID: r.ID, Kind: api.EventNote, Text: "x"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStartForgetsFinishedRunsOlderThanKeepDays(t *testing.T) {
	h := newHub(t)
	now := time.Now()
	seed(t, h.dir, oldDoneRun("r-20260101T000000-old00001", now.Add(-20*24*time.Hour)), oldDoneRun("r-20260101T000000-new00001", now.Add(-2*24*time.Hour)))
	h.o.Config.KeepDays = 14
	h.start()
	eventually(t, "the old run to go", func() bool { _, ok := loadRuns(t, h.dir)["r-20260101T000000-old00001"]; return !ok })
	if _, ok := loadRuns(t, h.dir)["r-20260101T000000-new00001"]; !ok {
		t.Error("a run inside the window was forgotten")
	}
	if _, err := os.Stat(filepath.Join(h.dir, "events", "r-20260101T000000-old00001.jsonl")); err == nil {
		t.Error("its event log is still on disk")
	}
	// The line is logged after the run is gone, so it can follow the check above.
	eventually(t, "the forget line", func() bool { return strings.Contains(h.log.String(), "forgot 1 finished run") })
	mustContain(t, h.log.String(), "forgot 1 finished run")
}

func TestTheHubForgetsAgainWhileItRuns(t *testing.T) {
	h := newHub(t)
	h.o.KeepFor = 100 * time.Millisecond
	h.o.PruneEvery = 20 * time.Millisecond
	h.start()
	a := h.submit(shaA, "one") // a running hub only knows its own runs: let this one finish and age past KeepFor
	eventually(t, "a to finish and age out", func() bool {
		_, err := h.client().Get(context.Background(), a.ID)
		var se *client.StatusError
		return errors.As(err, &se) && se.NotFound()
	})
	if _, ok := loadRuns(t, h.dir)[a.ID]; ok {
		t.Error("the run file is still on disk")
	}
}

func TestAHealthyLoopKeepsTheWatchdogQuiet(t *testing.T) {
	h := newHub(t)
	exited := make(chan int, 4)
	h.o.Exit = func(c int) { exited <- c }
	h.o.Watchdog = 300 * time.Millisecond
	h.o.WatchdogEvery = 20 * time.Millisecond
	h.start()
	select {
	case c := <-exited:
		t.Fatalf("the watchdog tripped on a healthy hub (exit %d)\n%s", c, h.log)
	case <-time.After(700 * time.Millisecond):
	}
}

func loadRuns(t *testing.T, dir string) map[string]api.Run {
	t.Helper()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	runs, _, err := s.LoadRuns()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]api.Run{}
	for _, r := range runs {
		out[r.ID] = r
	}
	return out
}

func mustContain(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("log does not contain %q:\n%s", p, s)
		}
	}
}
