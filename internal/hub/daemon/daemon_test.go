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
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/server"
	"github.com/koficodedat/idem/internal/hub/store"
)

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
	eventually(t, "the hub to refuse new runs", func() bool {
		_, err := h.client().Submit(context.Background(), api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaB, Ref: "refs/heads/b"})
		var se *client.StatusError
		return errors.As(err, &se) && se.Draining()
	})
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
	if got := loadRuns(t, h.dir)[a.ID].Outcome; got != api.OutcomePass {
		t.Errorf("the working run must finish before the exit; outcome %q", got)
	}
	mustContain(t, h.log.String(), "binary changed")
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
	mustContain(t, h.log.String(), "goroutine ", "watchdog")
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
