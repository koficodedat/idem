package runner

import (
	"context"
	"errors"
	"io"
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
	name string // the running step's container; "" between steps and during a built-in step
	gen  int    // changes at each step start and end
	done chan struct{}
}

// startHang starts watching an attempt of job, whose steps run under ctx; stop ends them with a cause. Nil when the
// job has no hang window or ex runs no containers.
func (o Options) startHang(ctx context.Context, ex executor, job *config.Job, stop context.CancelCauseFunc) *hangRun {
	namer, ok := ex.(containerNamer)
	window := o.hangWindow(job)
	if !ok || window <= 0 {
		return nil
	}
	h := &hangRun{hooks: o.hang.withDefaults(), ex: namer, job: job, done: make(chan struct{})}
	h.w = newHangWatch(window, h.hooks.now)
	go h.poll(ctx, o, stop)
	return h
}

// stepStarted says step i of the attempt (the executor's number) starts: a `run:` step in its own container, a
// built-in step in none. The window starts again.
func (h *hangRun) stepStarted(i int, s config.Step) {
	if h == nil {
		return
	}
	name := ""
	if s.Uses == "" {
		name = h.ex.containerName(h.job, i)
	}
	h.mu.Lock()
	h.name, h.gen = name, h.gen+1
	h.mu.Unlock()
	h.w.Output()
}

// stepEnded says the running step returned: until the next starts, there is no step container to read.
func (h *hangRun) stepEnded() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.name, h.gen = "", h.gen+1
	h.mu.Unlock()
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

// poll reads the running step's container every poll until ctx ends, and stops the job once it is hung. Every
// reading idem cannot vouch for is a gap: no step container, the host not calm, a failed or slow read, or a step that
// started or ended while the read ran (the read may be of another container).
func (h *hangRun) poll(ctx context.Context, o Options, stop context.CancelCauseFunc) {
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
		if _, now := h.current(); err != nil || slow || now != gen {
			h.w.Gap()
			continue
		}
		h.w.Read(r, h.hooks.now())
		if h.w.Hung() {
			stop(errHung)
			return
		}
	}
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
