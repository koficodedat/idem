package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/sample"
)

// The hang rule's thresholds (design §4.8.6).
const (
	// HangIdleCPU is the CPU, in cores over a read interval, under which a step container counts as idle. Proposed
	// (design §4.8.6).
	HangIdleCPU = 0.05
	// HangMaxGap is the longest interval between two reads; a longer one restarts the window. Proposed (design §4.8.6).
	HangMaxGap = 15 * time.Second
	// HangReadTimeout bounds one read of the container's cgroup; a slower read is a gap. Proposed (design §4.8.6).
	HangReadTimeout = 10 * time.Second
	// HangPressure is the container's io or memory pressure ("some avg60", percent) at which it counts as stalled by
	// the machine, not idle. Proposed (design §4.8.6).
	HangPressure = 10.0
	// HangPoll is how often the runner reads a running step's container (design §4.8.6: one sample each 5 s).
	HangPoll = 5 * time.Second
)

// StopNoProgress: the hang rule stopped a job with the network on, which leaves it not tested (design §4.8.6).
const StopNoProgress = "no-progress"

// errHung is the cause a hang stops its job with.
var errHung = errors.New("hung")

// hangWatch decides whether one attempt of a container job is hung (design §4.8.6). Its window starts at the first
// good read of a step container and starts again at each output of the step, each read that shows progress (CPU,
// block I/O, container pressure, a too-long interval) and each gap (no running step container, a failed or slow
// read, a stalled host). It is hung once its reads cover the window. A nil *hangWatch (window off) is never hung.
type hangWatch struct {
	window time.Duration
	now    func() time.Time

	mu    sync.Mutex
	start time.Time // the window's start; zero until the first good read after a gap
	last  time.Time // the last good read; zero: none since the last gap
	prev  sample.CgroupRead
}

// newHangWatch is a watcher with window, or nil when window is not positive (hang: off, no scheduler, not a
// container job).
func newHangWatch(window time.Duration, now func() time.Time) *hangWatch {
	if window <= 0 {
		return nil
	}
	return &hangWatch{window: window, now: now}
}

// Output says the step wrote something, or a step started: the window starts again now. Before the first good read
// after a gap the window has not started, and the read will start it.
func (w *hangWatch) Output() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.start.IsZero() {
		w.start = w.now()
	}
}

// Gap says a read could not be taken or trusted: no running step container, a failed or slow read, the step
// container changed, or the host under critical memory pressure or swapping. The window and the CPU baseline are
// dropped; the next good read starts both again.
func (w *hangWatch) Gap() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.start, w.last = time.Time{}, time.Time{}
}

// Read takes a good read r of the step container, taken at at. The first after a gap only sets the baseline and
// starts the window. A later one starts the window again when the interval is over HangMaxGap (or not positive), the
// CPU over it is HangIdleCPU cores or more, usage went down (another container), the block I/O changed, or the
// container's io or memory pressure is HangPressure or more.
func (w *hangWatch) Read(r sample.CgroupRead, at time.Time) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last.IsZero() {
		w.start, w.last, w.prev = at, at, r
		return
	}
	dt := at.Sub(w.last)
	busy := dt <= 0 || dt > HangMaxGap ||
		r.UsageUsec < w.prev.UsageUsec ||
		float64(r.UsageUsec-w.prev.UsageUsec)/1e6/dt.Seconds() >= HangIdleCPU ||
		r.IOBytes != w.prev.IOBytes ||
		r.IOSome60 >= HangPressure || r.MemSome60 >= HangPressure
	w.last, w.prev = at, r
	if busy {
		w.start = at
	}
}

// Hung reports whether the good reads since the window started cover the window.
func (w *hangWatch) Hung() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.start.IsZero() && !w.last.IsZero() && w.last.Sub(w.start) >= w.window
}

// hangHooks replace the watcher's poll interval, read timeout, cgroup read and clock in tests. Zero values are
// production's: HangPoll, HangReadTimeout, sample.ReadCgroup and time.Now (monotonic: it does not advance while the
// machine sleeps).
type hangHooks struct {
	poll, readTimeout time.Duration
	read              func(ctx context.Context, container string) (sample.CgroupRead, error)
	now               func() time.Time
}

func (h hangHooks) withDefaults() hangHooks {
	if h.poll <= 0 {
		h.poll = HangPoll
	}
	if h.readTimeout <= 0 {
		h.readTimeout = HangReadTimeout
	}
	if h.read == nil {
		h.read = sample.ReadCgroup
	}
	if h.now == nil {
		h.now = time.Now
	}
	return h
}

// hangWindow is job's hang window (design §4.8.6): its `hang:`, else config.DefaultHang; 0 for `hang: off`, a native
// run, or the scheduler off.
func (o Options) hangWindow(job *config.Job) time.Duration {
	switch {
	case !o.Monitor.Enabled() || o.Native || job.Hang < 0:
		return 0
	case job.Hang > 0:
		return job.Hang
	}
	return config.DefaultHang
}

// containerNamer is an executor whose steps run in containers it can name before they start.
type containerNamer interface {
	containerName(job *config.Job, i int) string
}

// hangRun is the hang watch of one attempt of a container job: the running step's container, and the goroutine that
// reads it every poll and stops the job with errHung once it is hung. A nil *hangRun watches nothing.
type hangRun struct {
	w     *hangWatch
	hooks hangHooks
	ex    containerNamer
	job   *config.Job

	mu   sync.Mutex
	name string                  // the running step's container; "" between steps and during a built-in step
	gen  int                     // changes at each step start and end
	stop context.CancelCauseFunc // ends the running step; nil between steps
	// good counts the running step's good reads; failed is its first read that failed for a reason other than its
	// container not running (readFailure).
	good   int
	failed error
	done   chan struct{}
}

// startHang starts watching an attempt of job until ctx ends. Nil when the job has no hang window or ex runs no
// containers.
func (o Options) startHang(ctx context.Context, ex executor, job *config.Job) *hangRun {
	namer, ok := ex.(containerNamer)
	window := o.hangWindow(job)
	if !ok || window <= 0 {
		return nil
	}
	h := &hangRun{hooks: o.hang.withDefaults(), ex: namer, job: job, done: make(chan struct{})}
	h.w = newHangWatch(window, h.hooks.now)
	go h.poll(ctx, o)
	return h
}

// stepStarted says step i of the attempt (the executor's number) starts: a `run:` step in its own container, a
// built-in step in none. stop ends that step, and only that step. The window starts again.
func (h *hangRun) stepStarted(i int, s config.Step, stop context.CancelCauseFunc) {
	if h == nil {
		return
	}
	name := ""
	if s.Uses == "" {
		name = h.ex.containerName(h.job, i)
	}
	h.mu.Lock()
	h.name, h.gen, h.stop, h.good, h.failed = name, h.gen+1, stop, 0, nil
	h.mu.Unlock()
	h.w.Output()
}

// stepEnded says the running step returned: until the next starts, there is no step container to read. When no read
// of the step's container succeeded and one failed for a reason other than its not running (an image without cat),
// the step had no hang detection, and log says so once. The step has returned, so the line follows all its output.
func (h *hangRun) stepEnded(log io.Writer) {
	if h == nil {
		return
	}
	h.mu.Lock()
	good, failed := h.good, h.failed
	h.name, h.gen, h.stop = "", h.gen+1, nil
	h.mu.Unlock()
	if good == 0 && failed != nil {
		fmt.Fprintf(log, "[idem] no hang detection: cannot read the step container's cgroup: %v\n", failed)
	}
}

func (h *hangRun) current() (string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.name, h.gen
}

// log wraps a step's log: any byte the step writes is output.
func (h *hangRun) log(w io.Writer) io.Writer {
	if h == nil {
		return w
	}
	return outputWriter{w: w, h: h.w}
}

// wait returns once the read goroutine has ended. Its context must be done.
func (h *hangRun) wait() {
	if h != nil {
		<-h.done
	}
}

// window is the hang window, 0 for none.
func (h *hangRun) window() time.Duration {
	if h == nil {
		return 0
	}
	return h.w.window
}

// poll reads the running step's container every poll until ctx ends, and stops the running step once it is hung.
// Every reading idem cannot vouch for is a gap: no step container, the host not calm, a failed or slow read, a step
// that started or ended while the read ran (the read may be of another container), or another job of the run inside a
// step. That last gap means a hang beside a long job of the same run is caught one window after that job ends, or the
// job ends at its timeout and is not tested: a job blocked on a lock or a server another job of the run holds (they
// share the workspace and cache volumes) looks idle in its own cgroup, and must never be posted as hung.
func (h *hangRun) poll(ctx context.Context, o Options) {
	defer close(h.done)
	t := time.NewTicker(h.hooks.poll)
	defer t.Stop()
	readOf := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		name, gen := h.current()
		if name == "" || !o.Monitor.HostCalm() {
			h.w.Gap()
			continue
		}
		if name != readOf {
			h.w.Gap() // a new step container: its usage says nothing about the last one's
			readOf = name
		}
		rctx, cancel := context.WithTimeout(ctx, h.hooks.readTimeout)
		r, err := h.hooks.read(rctx, name)
		slow := rctx.Err() != nil
		cancel()
		if ctx.Err() != nil {
			return
		}
		if _, now := h.current(); now != gen || o.running.others(h.job.Name) {
			h.w.Gap()
			continue
		}
		if err != nil || slow {
			if err != nil && !slow && readFailure(err) {
				h.mu.Lock()
				if h.gen == gen && h.failed == nil {
					h.failed = err
				}
				h.mu.Unlock()
			}
			h.w.Gap()
			continue
		}
		h.mu.Lock()
		if h.gen == gen {
			h.good++
		}
		h.mu.Unlock()
		h.w.Read(r, h.hooks.now())
		if !h.w.Hung() {
			continue
		}
		// Stop the step only if it is still the one read: a step whose own exit came first ran to its end. Then, or
		// after a stop, keep watching: a later step must be watched too.
		h.mu.Lock()
		if h.gen == gen && h.stop != nil {
			h.stop(errHung)
		}
		h.mu.Unlock()
		h.w.Gap()
	}
}

// runningSteps counts the steps each job of a run (a session) is inside. The jobs of a run share the workspace volume
// and the cache volumes, so a job may wait on a lock or a server another of them holds, and its own cgroup then looks
// idle. While another job works the hang rule takes no reading (design §4.8.6). A nil *runningSteps counts nothing.
type runningSteps struct {
	mu sync.Mutex
	n  map[string]int
}

func (s *runningSteps) start(job string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n == nil {
		s.n = map[string]int{}
	}
	s.n[job]++
}

func (s *runningSteps) end(job string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n[job]--; s.n[job] <= 0 {
		delete(s.n, job)
	}
}

// others reports whether a job other than job is inside a step.
func (s *runningSteps) others(job string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for j := range s.n {
		if j != job {
			return true
		}
	}
	return false
}

// readFailure reports whether err says the step container could not be read for a reason other than its not running
// (not yet, no more, stopping as the read began, or paused), which is a gap of every job: an image without cat, a
// missing cgroup file.
func readFailure(err error) bool {
	s := err.Error()
	for _, normal := range []string{"No such container", "is not running", "is paused", "cannot exec in a stopped container"} {
		if strings.Contains(s, normal) {
			return false
		}
	}
	return true
}

// outputWriter tells the watcher of every write.
type outputWriter struct {
	w io.Writer
	h *hangWatch
}

func (o outputWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		o.h.Output()
	}
	return o.w.Write(p)
}

// hungReason is a hung job's reason (design §4.8.6): a failure with the network off, not tested with it on.
func hungReason(window time.Duration, net bool) string {
	if net {
		return "no output, CPU or disk use for " + window.String() + " with the network on, not tested"
	}
	return "hung: no output, CPU or disk use for " + window.String() + "; if it waits on purpose, raise or turn off `hang:` in .idem.yml"
}
