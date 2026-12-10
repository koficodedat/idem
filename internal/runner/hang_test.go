package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sample"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/ui"
	"github.com/koficodedat/idem/internal/userconfig"
)

// Design §4.8.6: a container job is hung when, for its whole hang window, its step wrote no output, and every read of
// the step container's own cgroup showed under 0.05 cores, no block I/O and container pressure under 10%, with no gap
// and no interval over 15 s. Any of those restarts the window.

var hangT0 = time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)

// vclock is a clock that moves only when told to.
type vclock struct {
	mu sync.Mutex
	t  time.Time
}

func newVClock() *vclock { return &vclock{t: hangT0} }

func (c *vclock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *vclock) set(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = hangT0.Add(d)
	return c.t
}

func (c *vclock) add(d time.Duration) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	return c.t.Sub(hangT0)
}

// idleAt is a read of a container that used cores since hangT0.
func idleAt(at time.Duration, cores float64) sample.CgroupRead {
	return sample.CgroupRead{UsageUsec: 1_000_000 + int64(cores*float64(at.Microseconds()))}
}

// drive reads every 5 s from 0 to until with read (which may also call Output or Gap first), and returns when Hung
// first said yes (-1 for never).
func drive(w *hangWatch, c *vclock, until time.Duration, read func(at time.Duration) (sample.CgroupRead, bool)) time.Duration {
	for at := time.Duration(0); at <= until; at += 5 * time.Second {
		c.set(at)
		r, ok := read(at)
		if !ok {
			continue
		}
		w.Read(r, c.now())
		if w.Hung() {
			return at
		}
	}
	return -1
}

func TestHangWatch(t *testing.T) {
	const m = time.Minute
	for _, c := range []struct {
		name string
		read func(w *hangWatch, at time.Duration) (sample.CgroupRead, bool)
		want time.Duration
	}{
		{"idle reads for the window", func(_ *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			return idleAt(at, 0.001), true
		}, 3 * m},
		{"just under 0.05 cores is idle", func(_ *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			return idleAt(at, 0.049), true
		}, 3 * m},
		{"output at 2m", func(w *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			if at == 2*m {
				w.Output() // the clock reads 2m
			}
			return idleAt(at, 0), true
		}, 5 * m},
		{"0.06 cores over the interval ending at 1m", func(_ *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			r := idleAt(at, 0)
			if at >= m {
				r.UsageUsec += 300_000 // 0.3 s of CPU in the 5 s to 1m: 0.06 cores
			}
			return r, true
		}, 4 * m},
		{"a 20 s interval at 1m", func(_ *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			if at > m && at < m+20*time.Second {
				return sample.CgroupRead{}, false // no read: idem or Docker stalled
			}
			return idleAt(at, 0), true
		}, m + 20*time.Second + 3*m},
		{"a gap at 1m (the step container not running yet)", func(w *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			if at == m {
				w.Gap()
				return sample.CgroupRead{}, false
			}
			return idleAt(at, 0), true
		}, m + 5*time.Second + 3*m},
		{"io pressure 12% at 1m", func(_ *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			r := idleAt(at, 0)
			if at == m {
				r.IOSome60 = 12
			}
			return r, true
		}, 4 * m},
		{"memory pressure 12% at 1m", func(_ *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			r := idleAt(at, 0)
			if at == m {
				r.MemSome60 = 12
			}
			return r, true
		}, 4 * m},
		{"I/O-bound: flat CPU, block I/O growing", func(_ *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			r := idleAt(at, 0)
			r.IOBytes = int64(at/time.Second) * 4096
			return r, true
		}, -1},
		{"a busy job", func(_ *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			return idleAt(at, 1), true
		}, -1},
		{"usage going down (another container) at 1m", func(_ *hangWatch, at time.Duration) (sample.CgroupRead, bool) {
			r := idleAt(at, 0)
			if at >= m {
				r.UsageUsec = 10
			}
			return r, true
		}, 4 * m},
	} {
		t.Run(c.name, func(t *testing.T) {
			clock := newVClock()
			w := newHangWatch(3*m, clock.now)
			if got := drive(w, clock, 10*m, func(at time.Duration) (sample.CgroupRead, bool) { return c.read(w, at) }); got != c.want {
				t.Errorf("hung at %v, want %v", got, c.want)
			}
		})
	}
}

// A window with no reads in it is not a hang: Hung needs reads that cover it.
func TestHangWatchNeedsReadsThatCoverTheWindow(t *testing.T) {
	clock := newVClock()
	w := newHangWatch(3*time.Minute, clock.now)
	for at := time.Duration(0); at <= time.Minute; at += 5 * time.Second {
		w.Read(idleAt(at, 0), clock.set(at))
	}
	clock.set(10 * time.Minute)
	if w.Hung() {
		t.Error("hung with no read after 1m")
	}
}

func TestHangWatchOff(t *testing.T) {
	for _, window := range []time.Duration{0, config.HangOff} {
		w := newHangWatch(window, time.Now)
		if w != nil {
			t.Fatalf("window %v: a watcher", window)
		}
		w.Output()
		w.Gap()
		w.Read(sample.CgroupRead{}, time.Now())
		if w.Hung() {
			t.Errorf("window %v: hung", window)
		}
	}
}

// ---- the runner ----

// silentExec stands for a container executor whose steps write nothing and run until stopped. A step i < len(exit)
// instead exits by itself with exit[i] once its channel closes. say, when closed, makes the running step write one
// line. It records the virtual time each step started.
type silentExec struct {
	clock *vclock
	exit  []chan int
	say   chan struct{}
	// ownExit, when set, is what step 0 returns (code, no error) when its context ends: its own exit reached Run
	// before idem's stop did.
	ownExit *int
	// other, when set, names a job whose step closes otherStarted as it starts, and exits 0 by itself once otherExit
	// closes.
	other        string
	otherStarted chan struct{}
	otherExit    chan struct{}
	mu           sync.Mutex
	starts       []time.Duration
	live         []bool // whether each step's context was live when it started
	sctx         context.Context
}

// hungStop reports whether idem's hang rule has stopped the running step. The watcher stops the step in the same
// goroutine that took the read that found it hung, so no read the fake answers after this is true can be an earlier one.
func (f *silentExec) hungStop() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sctx != nil && errors.Is(context.Cause(f.sctx), errHung)
}

func (f *silentExec) containerName(job *config.Job, i int) string {
	return fmt.Sprintf("idem-R-%s-%d", job.Name, i)
}

func (f *silentExec) step(ctx context.Context, job *config.Job, i int, _ config.Step, log io.Writer) (int, error) {
	if f.other != "" && job.Name == f.other {
		close(f.otherStarted)
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-f.otherExit:
			return 0, nil
		}
	}
	f.mu.Lock()
	f.starts = append(f.starts, f.clock.now().Sub(hangT0))
	f.live = append(f.live, ctx.Err() == nil)
	f.sctx = ctx
	f.mu.Unlock()
	var exit chan int
	if i < len(f.exit) {
		exit = f.exit[i]
	}
	say := f.say
	for {
		select {
		case <-ctx.Done():
			if f.ownExit != nil && i%1000 == 0 {
				return *f.ownExit, nil
			}
			return -1, ctx.Err()
		case code := <-exit:
			return code, nil
		case <-say:
			_, _ = io.WriteString(log, "still here\n")
			say = nil
		}
	}
}

func (f *silentExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

func (f *silentExec) startedAt(i int) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts[i]
}

// cgroupFake answers the hang watcher's reads. Each read moves the virtual clock 50 ms: the watcher's time is the
// reads' time, whatever the real poll is. answer gives the read for the read's number (from 1) and virtual time.
type cgroupFake struct {
	clock  *vclock
	frozen func() bool // true once the job is stopped: the watcher goes on reading until its context ends, and those reads must not move the time the tests check
	answer func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error)
	mu     sync.Mutex
	n      int
	names  map[string]bool
	last   time.Duration
}

func (f *cgroupFake) read(ctx context.Context, name string) (sample.CgroupRead, error) {
	if f.frozen != nil && f.frozen() {
		return sample.CgroupRead{}, errors.New("job stopped")
	}
	at := f.clock.add(50 * time.Millisecond)
	f.mu.Lock()
	f.n++
	n := f.n
	if f.names == nil {
		f.names = map[string]bool{}
	}
	f.names[name] = true
	f.last = at
	f.mu.Unlock()
	return f.answer(ctx, n, at)
}

func (f *cgroupFake) reads() (int, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n, f.last
}

func flat(context.Context, int, time.Duration) (sample.CgroupRead, error) {
	return sample.CgroupRead{UsageUsec: 5_000_000}, nil
}

// hangJob runs job a of jobs as a container job under mon, with ex, fake reads and the hang window set to window.
func hangJob(t *testing.T, mon *load.Monitor, jobs string, window time.Duration, ex *silentExec, f *cgroupFake) JobResult {
	t.Helper()
	return hangJobWith(t, mon, jobs, window, ex, f, nil)
}

// hangMon is a monitor in mode whose host is calm, stopped when the test ends.
func hangMon(t *testing.T, mode userconfig.Mode) *load.Monitor {
	m := busyCores(t, mode, 0)
	t.Cleanup(m.Stop)
	return m
}

func newHangRig(answer func(context.Context, int, time.Duration) (sample.CgroupRead, error)) (*silentExec, *cgroupFake) {
	c := newVClock()
	ex := &silentExec{clock: c}
	return ex, &cgroupFake{clock: c, answer: answer, frozen: ex.hungStop}
}

const hangWindow = 300 * time.Millisecond

func TestHungJobWithTheNetworkOffFails(t *testing.T) {
	for _, mode := range []userconfig.Mode{userconfig.Observe, userconfig.Enforce} {
		t.Run(string(mode), func(t *testing.T) {
			mon := hangMon(t, mode)
			ex, f := newHangRig(flat)
			r := hangJob(t, mon, "{a: {timeout: 1m, steps: [{run: x}]}}", hangWindow, ex, f)
			mon.Finish(load.RunEnd{})
			if !r.Hung || !r.Failure() || r.Verdict() != sched.VerdictFailure || r.Stop != "" || r.StoppedBy != "" || r.Exit != nil {
				t.Fatalf("result %+v", r)
			}
			want := "hung: no output, CPU or disk use for 300ms; if it waits on purpose, raise or turn off `hang:` in .idem.yml"
			if r.Reason != want {
				t.Errorf("reason %q, want %q", r.Reason, want)
			}
			res := &Result{Jobs: []JobResult{r}}
			if f := res.Failed([]string{"a"}); len(f) != 1 || res.Untested([]string{"a"}) != nil {
				t.Errorf("failed %v, untested %v", f, res.Untested([]string{"a"}))
			}
			ls := jobLines(t, mon)
			if len(ls) != 1 || !ls[0].Hung || ls[0].Stop != "" || ls[0].Outcome != sched.OutcomeGate || ls[0].Exit != nil {
				t.Errorf("line %+v", ls)
			}
			// The first read is the baseline; the window is 6 reads of 50 ms after it.
			if _, at := f.reads(); at != 50*time.Millisecond+hangWindow {
				t.Errorf("hung at %v, want %v", at, 50*time.Millisecond+hangWindow)
			}
		})
	}
}

// With the network on a hang may be a wait on a registry or a site: never a failure. It is not tested,
// stop no-progress, and the run's message says so (design §4.8.6).
func TestHungJobWithTheNetworkOnIsNotTested(t *testing.T) {
	for _, mode := range []userconfig.Mode{userconfig.Observe, userconfig.Enforce} {
		t.Run(string(mode), func(t *testing.T) {
			mon := hangMon(t, mode)
			ex, f := newHangRig(flat)
			r := hangJob(t, mon, "{a: {network: true, timeout: 1m, steps: [{run: x}]}}", hangWindow, ex, f)
			mon.Finish(load.RunEnd{})
			if !r.Hung || r.Failure() || r.Verdict() != sched.VerdictNotTested || r.Stop != StopNoProgress || r.StoppedBy != StopNoProgress {
				t.Fatalf("result %+v", r)
			}
			res := &Result{Jobs: []JobResult{r}}
			var se *SlowError
			if u := res.Untested([]string{"a"}); !errors.As(u, &se) || se.Stop() != StopNoProgress {
				t.Fatalf("untested %v", u)
			}
			if got, want := se.Error(), "not tested: a made no progress for 300ms with the network on"; got != want {
				t.Errorf("message %q, want %q", got, want)
			}
			if se.HangHint() != "" {
				t.Errorf("hint %q for a job idem found hung", se.HangHint())
			}
			ls := jobLines(t, mon)
			if len(ls) != 1 || !ls[0].Hung || ls[0].Stop != StopNoProgress || ls[0].Outcome != sched.OutcomeNotTested {
				t.Errorf("line %+v", ls)
			}
		})
	}
}

// A job busy with no output is not hung: it runs on to its timeout and is not tested.
func TestBusySilentJobIsNotHung(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	ex, f := newHangRig(func(_ context.Context, _ int, at time.Duration) (sample.CgroupRead, error) {
		return sample.CgroupRead{UsageUsec: at.Microseconds()}, nil // one core
	})
	r := hangJob(t, mon, "{a: {timeout: 300ms, steps: [{run: x}]}}", hangWindow, ex, f)
	if r.Hung || r.Stop != StopTimeout || r.Failure() {
		t.Errorf("result %+v", r)
	}
	if n, _ := f.reads(); n < 10 {
		t.Errorf("%d reads: the watcher did not run", n)
	}
}

// A step container that is slow to start is a gap, not idle time: the window starts at the first good read.
func TestSlowStartIsAGap(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	ex, f := newHangRig(func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error) {
		if at <= 400*time.Millisecond {
			return sample.CgroupRead{}, errors.New("docker: exit status 1: Error response from daemon: No such container: idem-R-a-0")
		}
		return flat(ctx, n, at)
	})
	r := hangJob(t, mon, "{a: {timeout: 1m, steps: [{run: x}]}}", hangWindow, ex, f)
	if !r.Hung {
		t.Fatalf("result %+v", r)
	}
	if _, at := f.reads(); at != 450*time.Millisecond+hangWindow {
		t.Errorf("hung at %v, want 300ms after the first good read at 450ms", at)
	}
}

// Failed reads after good ones (the container stopped answering, Docker restarting) are a gap: the window starts again
// at the next good read, not at the last good read before them.
func TestFailedReadsRestartTheWindow(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	ex, f := newHangRig(func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error) {
		if at > 150*time.Millisecond && at <= 400*time.Millisecond {
			return sample.CgroupRead{}, errors.New("docker: exit status 1: Error response from daemon: container idem-R-a-0 is not running")
		}
		return flat(ctx, n, at)
	})
	r := hangJob(t, mon, "{a: {timeout: 1m, steps: [{run: x}]}}", hangWindow, ex, f)
	if _, at := f.reads(); !r.Hung || at != 450*time.Millisecond+hangWindow {
		t.Errorf("hung %v at %v, want 300ms after the first good read after the gap, at 450ms", r.Hung, at)
	}
}

// A read slower than its timeout is a gap: a stalled Docker is never a hang.
func TestSlowReadIsAGap(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	ex, f := newHangRig(func(ctx context.Context, _ int, _ time.Duration) (sample.CgroupRead, error) {
		<-ctx.Done()
		return sample.CgroupRead{}, ctx.Err()
	})
	cfg := "{a: {timeout: 300ms, steps: [{run: x}]}}"
	r := hangJobWith(t, mon, cfg, hangWindow, ex, f, func(h *hangHooks) { h.readTimeout = 5 * time.Millisecond })
	if r.Hung || r.Stop != StopTimeout {
		t.Errorf("result %+v", r)
	}
	if n, _ := f.reads(); n < 3 {
		t.Errorf("%d reads", n)
	}
}

// A read that returns, but later than its timeout, is a gap too.
func TestLateReadIsAGap(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	ex, f := newHangRig(func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error) {
		<-ctx.Done() // the reader ignores the cancel and answers anyway
		return flat(ctx, n, at)
	})
	r := hangJobWith(t, mon, "{a: {timeout: 300ms, steps: [{run: x}]}}", hangWindow, ex, f, func(h *hangHooks) { h.readTimeout = 5 * time.Millisecond })
	if r.Hung || r.Stop != StopTimeout {
		t.Errorf("result %+v", r)
	}
}

// Pressure inside the container is a stall of the machine, not of the job: never hung; the timeout ends it, not tested.
func TestContainerPressureIsNotAHang(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	ex, f := newHangRig(func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error) {
		r, _ := flat(ctx, n, at)
		r.IOSome60 = 50
		return r, nil
	})
	r := hangJob(t, mon, "{a: {timeout: 300ms, steps: [{run: x}]}}", hangWindow, ex, f)
	if r.Hung || r.Stop != StopTimeout || r.Failure() || r.Verdict() != sched.VerdictNotTested {
		t.Errorf("result %+v", r)
	}
}

// Host memory pressure at critical (or swap over the gate) is a gap in every sample: never hung.
func TestHostPressureIsAGap(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	mon.Take = func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 64 << 30}, VMCap: sched.Pool{CPU: 12, Mem: 32 << 30}, MemPressure: sched.CriticalPressure}, nil
	}
	ex, f := newHangRig(flat)
	r := hangJob(t, mon, "{a: {timeout: 300ms, steps: [{run: x}]}}", hangWindow, ex, f)
	if r.Hung || r.Stop != StopTimeout {
		t.Errorf("result %+v", r)
	}
}

// A window longer than the job's timeout never fires: the timeout ends the job (real clock here).
func TestTimeoutBeforeTheWindow(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	ex, f := newHangRig(flat)
	r := hangJobWith(t, mon, "{a: {timeout: 300ms, steps: [{run: x}]}}", time.Second, ex, f, func(h *hangHooks) {
		h.now = time.Now
		h.read = func(context.Context, string) (sample.CgroupRead, error) { return sample.CgroupRead{UsageUsec: 5}, nil }
	})
	if r.Hung || r.Stop != StopTimeout {
		t.Errorf("result %+v", r)
	}
}

// Output restarts the window.
func TestOutputRestartsTheWindow(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	say := make(chan struct{})
	ex, f := newHangRig(func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error) {
		if n == 4 {
			close(say) // at 200 ms: the step writes a line
		}
		return flat(ctx, n, at)
	})
	ex.say = say
	r := hangJob(t, mon, "{a: {timeout: 1m, steps: [{run: x}]}}", hangWindow, ex, f)
	if _, at := f.reads(); !r.Hung || at < 200*time.Millisecond+hangWindow {
		t.Errorf("hung %v at %v, want no earlier than 300ms after the output at 200ms", r.Hung, at)
	}
}

// A step boundary restarts the window: the new step's container is another container.
func TestStepBoundaryRestartsTheWindow(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	first := make(chan int, 1)
	ex, f := newHangRig(func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error) {
		if n == 5 {
			first <- 0 // at 250 ms, step 1 exits 0 by itself
		}
		return flat(ctx, n, at)
	})
	ex.exit = []chan int{first}
	r := hangJob(t, mon, "{a: {timeout: 1m, steps: [{run: x}, {run: y}]}}", hangWindow, ex, f)
	if !r.Hung {
		t.Fatalf("result %+v", r)
	}
	if _, at := f.reads(); at < ex.startedAt(1)+hangWindow {
		t.Errorf("hung at %v, want no earlier than 300ms after step 2 started at %v", at, ex.startedAt(1))
	}
	if !f.names["idem-R-a-0"] || !f.names["idem-R-a-1"] {
		t.Errorf("read %v, want each step's own container", f.names)
	}
}

// Only container jobs of a run with the scheduler on have a watcher: not a native job, not `hang: off`.
func TestNoWatcherForNativeOrHangOff(t *testing.T) {
	for name, edit := range map[string]func(*Options){
		"native":   func(o *Options) { o.Native = true },
		"hang off": func(o *Options) { o.Config.Jobs["a"].Hang = config.HangOff },
	} {
		t.Run(name, func(t *testing.T) {
			mon := hangMon(t, userconfig.Observe)
			ex, f := newHangRig(flat)
			r := hangJobWith(t, mon, "{a: {timeout: 200ms, steps: [{run: x}]}}", hangWindow, ex, f, nil, edit)
			if n, _ := f.reads(); n != 0 || r.Hung {
				t.Errorf("%d reads, result %+v", n, r)
			}
		})
	}
}

// hangJobWith is hangJob with the hooks, then the options, changed first (nil for none).
func hangJobWith(t *testing.T, mon *load.Monitor, jobs string, window time.Duration, ex *silentExec, f *cgroupFake, hooks func(*hangHooks), edits ...func(*Options)) JobResult {
	t.Helper()
	cfg, err := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: " + jobs + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Jobs["a"].Hang = window // under config.MinHang: set past validation
	o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
		View: &ui.Plain{W: io.Discard}, Monitor: mon, Alive: func(lock.Holder) bool { return true }, abort: func(error) {},
		hang: hangHooks{poll: time.Millisecond, read: f.read, now: f.clock.now}}
	if hooks != nil {
		hooks(&o.hang)
	}
	for _, e := range edits {
		if e != nil {
			e(&o)
		}
	}
	return runJob(context.Background(), o, ex, cfg.Jobs["a"])
}

// The design's message names the job and the window.
func TestSlowErrorNamesANoProgressJob(t *testing.T) {
	e := &SlowError{Jobs: []JobResult{
		{Name: "e2e", Stop: StopTimeout, Limit: 8 * time.Minute, Ran: 8 * time.Minute},
		{Name: "audit", Stop: StopNoProgress, Limit: 3 * time.Minute},
	}}
	want := "not tested: too slow on this machine: e2e reached its 8m0s timeout, ran 8m0s, CPU use unknown; audit made no progress for 3m0s with the network on"
	if got := e.Error(); got != want {
		t.Errorf("message\n%q, want\n%q", got, want)
	}
	if e.Stop() != StopTimeout || !strings.HasPrefix(e.HangHint(), "; ") {
		t.Errorf("stop %q, hint %q", e.Stop(), e.HangHint())
	}
}

// A step whose own exit reached idem before the hang rule's stop did ran to its end: its exit is the verdict, not a
// hang (the step exited by itself).
func TestStepThatExitsAsTheHangFiresIsNotHung(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	ex, f := newHangRig(flat)
	zero := 0
	ex.ownExit = &zero
	r := hangJob(t, mon, "{a: {timeout: 1m, steps: [{run: x}]}}", hangWindow, ex, f)
	if r.Hung || !r.OK || r.Exit == nil || *r.Exit != 0 {
		t.Errorf("result %+v", r)
	}
}

// After a step won that race, the next step starts with a live context and is still watched: it hangs by itself.
func TestStepAfterARaceStartsLiveAndIsWatched(t *testing.T) {
	mon := hangMon(t, userconfig.Observe)
	ex, f := newHangRig(flat)
	zero := 0
	ex.ownExit = &zero
	r := hangJob(t, mon, "{a: {timeout: 1m, steps: [{run: x}, {run: y}]}}", hangWindow, ex, f)
	ex.mu.Lock()
	live := append([]bool(nil), ex.live...)
	ex.mu.Unlock()
	if len(live) != 2 || !live[1] {
		t.Fatalf("steps started live: %v", live)
	}
	if !r.Hung || !r.Failure() {
		t.Errorf("result %+v: want step 2 hung", r)
	}
	if _, at := f.reads(); at < ex.startedAt(1)+hangWindow {
		t.Errorf("hung at %v, want no earlier than 300ms after step 2 started at %v", at, ex.startedAt(1))
	}
}

// Jobs of one run share the workspace volume and the cache volumes: a job blocked on a lock or a server another job of
// the run holds looks idle in its own cgroup. While another job of the run is inside a step, every read is a gap.
func TestHangWaitsWhileAnotherJobOfTheRunWorks(t *testing.T) {
	t.Run("the other job ends", func(t *testing.T) {
		mon := hangMon(t, userconfig.Observe)
		steps := &runningSteps{}
		steps.start("b")
		ex, f := newHangRig(func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error) {
			if n == 8 {
				steps.end("b") // at 400 ms
			}
			return flat(ctx, n, at)
		})
		r := hangJobWith(t, mon, "{a: {timeout: 1m, steps: [{run: x}]}}", hangWindow, ex, f, nil, func(o *Options) { o.running = steps })
		if _, at := f.reads(); !r.Hung || at != 400*time.Millisecond+hangWindow {
			t.Errorf("hung %v at %v, want 300ms after the other job ended at 400ms", r.Hung, at)
		}
	})
	t.Run("the other job works on", func(t *testing.T) {
		mon := hangMon(t, userconfig.Observe)
		steps := &runningSteps{}
		steps.start("b")
		ex, f := newHangRig(flat)
		r := hangJobWith(t, mon, "{a: {timeout: 300ms, steps: [{run: x}]}}", hangWindow, ex, f, nil, func(o *Options) { o.running = steps })
		if n, _ := f.reads(); r.Hung || r.Stop != StopTimeout || n < 10 {
			t.Errorf("%d reads, result %+v: want not hung, not tested at the timeout", n, r)
		}
	})
}

// The production wiring of the rule above: two real jobs of one session (Open, RunJobs), with no counter of the
// test's own. a's step is silent; b's step works until a's 8th read, then exits by itself. a is hung exactly one
// window after b's step ended, and never before.
func TestSessionHangWaitsForTheOtherJob(t *testing.T) {
	const yaml = "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n" +
		"  a: {timeout: 1m, steps: [{run: x}]}\n  b: {hang: off, timeout: 1m, steps: [{run: y}]}\n"
	o := sessionOptions(t, yaml)
	o.Monitor = hangMon(t, userconfig.Observe)
	o.Config.Jobs["a"].Hang = hangWindow // under config.MinHang: set past validation
	var s *Session
	ex, f := newHangRig(nil)
	ex.other, ex.otherStarted, ex.otherExit = "b", make(chan struct{}), make(chan struct{})
	f.answer = func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error) {
		switch n {
		case 1:
			<-ex.otherStarted // b is inside its step before a's first read
		case 8:
			close(ex.otherExit) // at 400 ms b's step exits by itself
			for s.o.running.others("a") {
				runtime.Gosched() // until runJob has counted b's step as ended
			}
		}
		return flat(ctx, n, at)
	}
	s = fakeSession(t, o, ex)
	s.o.Native = false // container jobs: they have a watcher (fakeSession opens a native session)
	s.o.hang = hangHooks{poll: time.Millisecond, read: f.read, now: f.clock.now}
	res, err := s.RunJobs(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := jobNamed(res, "a"), jobNamed(res, "b"); !a.Hung || b.Hung || !b.OK {
		t.Fatalf("a %+v\nb %+v", a, b)
	}
	if _, at := f.reads(); at != 400*time.Millisecond+hangWindow {
		t.Errorf("a hung at %v, want 300ms after b's step ended at 400ms", at)
	}
}

// The run counts its jobs' running steps: a job's own steps are not "another job".
func TestRunningSteps(t *testing.T) {
	var none *runningSteps
	none.start("a")
	if none.others("a") {
		t.Error("nil counter: others")
	}
	s := &runningSteps{}
	s.start("a")
	if s.others("a") || !s.others("b") {
		t.Error("a alone")
	}
	s.start("b")
	s.end("a")
	if !s.others("a") || s.others("b") {
		t.Error("b alone")
	}
	s.end("b")
	if s.others("a") || s.others("b") {
		t.Error("none")
	}
}

// An image that cannot serve the read gets no hang detection (design §4.8.6); its log says so once, after the step. A
// container that is not running yet (or any more) is a normal gap and says nothing.
func TestNoHangDetectionIsLogged(t *testing.T) {
	const line = "[idem] no hang detection: cannot read the step container's cgroup: "
	noCat := errors.New(`docker: exit status 127: OCI runtime exec failed: exec failed: unable to start container process: exec: "cat": executable file not found in $PATH`)
	for _, c := range []struct {
		name string
		err  error
		want int
	}{
		{"no cat", noCat, 1},
		{"not running", errors.New("docker: exit status 1: Error response from daemon: container idem-R-a-0 is not running"), 0},
		{"no such container", errors.New("docker: exit status 1: Error response from daemon: No such container: idem-R-a-0"), 0},
		{"paused", errors.New("docker: exit status 1: Error response from daemon: container idem-R-a-0 is paused, unpause the container before exec"), 0},
		{"stopping during the read", errors.New("docker: exit status 126: cannot exec in a stopped container: unknown"), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			mon := hangMon(t, userconfig.Observe)
			ex, f := newHangRig(func(context.Context, int, time.Duration) (sample.CgroupRead, error) {
				return sample.CgroupRead{}, c.err
			})
			r := hangJob(t, mon, "{a: {timeout: 200ms, steps: [{run: x}]}}", hangWindow, ex, f)
			b, err := os.ReadFile(r.LogPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(b), line); got != c.want {
				t.Errorf("%d lines %q in\n%s", got, line, b)
			}
			if c.want == 1 && !strings.Contains(string(b), line+noCat.Error()+"\n") {
				t.Errorf("log lacks the first error:\n%s", b)
			}
		})
	}
	t.Run("one good read", func(t *testing.T) {
		mon := hangMon(t, userconfig.Observe)
		ex, f := newHangRig(func(ctx context.Context, n int, at time.Duration) (sample.CgroupRead, error) {
			if n == 1 {
				return flat(ctx, n, at)
			}
			return sample.CgroupRead{}, noCat
		})
		r := hangJob(t, mon, "{a: {timeout: 200ms, steps: [{run: x}]}}", hangWindow, ex, f)
		if b, _ := os.ReadFile(r.LogPath); strings.Contains(string(b), line) {
			t.Errorf("a step with a good read says no hang detection:\n%s", b)
		}
	})
}
