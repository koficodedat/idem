package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sched"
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

// A recovery that hangs is bounded: the hub starts without it rather than trip its own watchdog. This is the real
// recovery (app.RecoverState) over a Docker that hangs and three leases of a dead hub: each lease's check asks Docker
// for its run, and none of them may take the bound again.
func TestARecoveryThatHangsIsBounded(t *testing.T) {
	state := t.TempDir()
	st := sched.Store{Dir: filepath.Join(state, "sched")}
	for _, run := range []string{"R1", "R2", "R3"} {
		c := exec.Command("true")
		if err := c.Run(); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RegisterLane(lock.Holder{PID: c.Process.Pid, RunID: run, Repo: "alpha", Job: "j", Sha: "abc"}, sched.InVM, sched.Light, 1<<30, 0); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\ncase \"$*\" in *' -a '*|volume*) exit 0;; esac\nexec sleep 60\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &docker.CLI{Bin: bin, Host: "h"}
	exited := make(chan int, 1)
	h := newHub(t)
	h.o.Exit = func(code int) { exited <- code }
	h.o.RecoverLimit = 500 * time.Millisecond
	h.o.Watchdog = 3 * time.Second
	h.o.Recover = func(ctx context.Context) (int, error) { return app.RecoverState(ctx, d, state) }
	start := time.Now()
	h.start()
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the hub took %v to start past a 500 ms recovery limit", took)
	}
	select {
	case code := <-exited:
		t.Errorf("the watchdog ended the hub (exit %d) during a bounded recovery", code)
	default:
	}
}

// helloChecks is the checks a hello reports now.
func helloChecks(t *testing.T, h *hub) []api.Check {
	t.Helper()
	hello, err := h.client().Hello(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return hello.Hello.Checks
}

// hello carries the worker's self-checks. They run in the background, once at start and then every SelfCheckEvery, not
// for every hello.
func TestHelloIncludesTheSelfChecksOfTheWorker(t *testing.T) {
	h := newHub(t)
	var mu sync.Mutex
	var runs int
	h.o.SelfCheck = func(context.Context, []string) []api.Check {
		mu.Lock()
		defer mu.Unlock()
		runs++
		return []api.Check{{Name: "docker", OK: true, Detail: "answers"}}
	}
	h.o.SelfCheckEvery = time.Hour
	h.start()
	eventually(t, "the first self-check result", func() bool {
		cs := helloChecks(t, h)
		return len(cs) == 1 && cs[0].Name == "docker"
	})
	h.submit(shaA, "feature-x")
	for i := 0; i < 3; i++ {
		helloChecks(t, h)
	}
	mu.Lock()
	defer mu.Unlock()
	if runs != 1 {
		t.Errorf("the self-checks ran %d times, want once (hellos do not run them)", runs)
	}
}

// Every interval the checks run again in the background, and they name the repositories of the runs.
func TestSelfChecksRunAgainEveryInterval(t *testing.T) {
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
	eventually(t, "a self-check that sees the run's repository", func() bool {
		mu.Lock()
		defer mu.Unlock()
		last := dirs[len(dirs)-1]
		return len(last) == 1 && last[0] == "/w/alpha/.git"
	})
}

// A Docker that answers slowly must not make hello slow: hello answers from the last result at once, and says
// "checking" until there is one. The client gives hello 2 s, and a hello that outlasts it reads as a wedged hub.
func TestAHelloNeverWaitsForASlowSelfCheck(t *testing.T) {
	h := newHub(t)
	release := make(chan struct{})
	h.o.SelfCheck = func(ctx context.Context, _ []string) []api.Check {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return []api.Check{{Name: "docker", Detail: "slow"}}
	}
	h.o.SelfCheckEvery = 50 * time.Millisecond
	h.start()
	opts := h.opts()
	opts.HelloTimeout = 0 // the client's default, 2 s
	start := time.Now()
	_, hello, err := client.Connect(context.Background(), opts)
	if err != nil {
		t.Fatalf("hello with the default client timeout: %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("hello took %v behind a slow self-check", took)
	}
	if len(hello.Hello.Checks) != 1 || hello.Hello.Checks[0].Name != "self-check" || !strings.Contains(hello.Hello.Checks[0].Detail, "checking") {
		t.Errorf("before the first result hello says %+v, want a self-check that is still checking", hello.Hello.Checks)
	}
	close(release)
	eventually(t, "the result to arrive", func() bool {
		cs := helloChecks(t, h)
		return len(cs) == 1 && cs[0].Name == "docker"
	})
}

// Stopping the hub ends a check that is still running: it does not outlive the hub.
func TestAStopEndsASelfCheckInFlight(t *testing.T) {
	h := newHub(t)
	started := make(chan struct{})
	h.o.SelfCheck = func(ctx context.Context, _ []string) []api.Check {
		close(started)
		<-ctx.Done()
		return nil
	}
	h.start()
	<-started
	h.cancel()
	if r := h.wait(10 * time.Second); r.err != nil {
		t.Errorf("stop: %+v", r)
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
