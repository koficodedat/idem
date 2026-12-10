package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
)

// order is the sequence of things the hub did, as a test reads it.
type order struct {
	mu  sync.Mutex
	log []string
}

func (o *order) add(s string) { o.mu.Lock(); o.log = append(o.log, s); o.mu.Unlock() }
func (o *order) get() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.log...)
}

type orderedWorker struct {
	core.Worker
	o *order
}

func (w orderedWorker) Run(ctx context.Context, run api.Run, v core.View) api.Verdict {
	w.o.add("run")
	return w.Worker.Run(ctx, run, v)
}

// The hub clears what a dead predecessor left behind once, at start, before it dispatches anything.
func TestTheHubRecoversBeforeItDispatchesAnything(t *testing.T) {
	h := newHub(t)
	var seq order
	h.o.Worker = orderedWorker{Worker: h.worker, o: &seq}
	h.o.Recover = func(context.Context) (int, error) { seq.add("recover"); return 3, nil }
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	got := seq.get()
	if len(got) < 2 || got[0] != "recover" || got[1] != "run" {
		t.Errorf("order %v, want recover then run", got)
	}
	n := 0
	for _, s := range got {
		if s == "recover" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("recover ran %d times", n)
	}
	if !strings.Contains(h.log.String(), "recovered 3") {
		t.Errorf("the log does not say what recovery removed:\n%s", h.log)
	}
}

// A recovery that fails is logged and does not stop the hub: it is housekeeping, and the next run reaps what it can.
func TestARecoveryThatFailsDoesNotStopTheHub(t *testing.T) {
	h := newHub(t)
	h.o.Recover = func(context.Context) (int, error) { return 0, errors.New("docker is not answering") }
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	if !strings.Contains(h.log.String(), "docker is not answering") {
		t.Errorf("the failure is not in the log:\n%s", h.log)
	}
}

// A recovery that hangs is bounded: the hub starts without it rather than trip its own watchdog.
func TestARecoveryThatHangsIsBounded(t *testing.T) {
	h := newHub(t)
	h.o.RecoverLimit = 100 * time.Millisecond
	h.o.Recover = func(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() }
	h.start()
	if !strings.Contains(h.log.String(), "recover") {
		t.Errorf("the log says nothing of the recovery:\n%s", h.log)
	}
}

// hello carries the self-checks of the worker, with the repositories the hub serves, and the hub does not run them for
// every hello.
func TestHelloIncludesTheSelfChecksOfTheRepositoriesItServes(t *testing.T) {
	h := newHub(t)
	var mu sync.Mutex
	var dirs [][]string
	h.o.SelfCheck = func(_ context.Context, gitDirs []string) []api.Check {
		mu.Lock()
		defer mu.Unlock()
		dirs = append(dirs, gitDirs)
		return []api.Check{{Name: "docker", OK: true, Detail: "answers"}}
	}
	h.o.SelfCheckEvery = time.Hour
	h.start()
	hello, err := h.client().Hello(context.Background())
	if err != nil || len(hello.Hello.Checks) != 1 || hello.Hello.Checks[0].Name != "docker" {
		t.Fatalf("hello %+v, %v", hello, err)
	}
	h.submit(shaA, "feature-x")
	if _, err := h.client().Hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dirs) != 1 {
		t.Errorf("the self-checks ran %d times for 3 hellos, want 1 (they are cached)", len(dirs))
	}
}

// Once a cached answer is old, the next hello runs the checks again, and they name the repositories of the runs.
func TestSelfChecksRunAgainAfterTheirCacheExpires(t *testing.T) {
	h := newHub(t)
	var mu sync.Mutex
	var dirs [][]string
	h.o.SelfCheck = func(_ context.Context, gitDirs []string) []api.Check {
		mu.Lock()
		defer mu.Unlock()
		dirs = append(dirs, gitDirs)
		return []api.Check{{Name: "disk-git", OK: true}}
	}
	h.o.SelfCheckEvery = 50 * time.Millisecond
	h.start()
	h.submit(shaA, "feature-x")
	time.Sleep(120 * time.Millisecond)
	if _, err := h.client().Hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	last := dirs[len(dirs)-1]
	if len(last) != 1 || last[0] != "/w/alpha/.git" {
		t.Errorf("served git dirs %v, want the submitted repository's common dir once", last)
	}
}

// The parts the hub was given are closed when it stops, after the engine has.
func TestTheHubClosesItsPartsWhenItStops(t *testing.T) {
	h := newHub(t)
	var seq order
	h.o.Close = func() { seq.add("close") }
	h.start()
	h.cancel()
	h.wait(10 * time.Second)
	if got := seq.get(); len(got) != 1 {
		t.Errorf("close ran %v", got)
	}
}
