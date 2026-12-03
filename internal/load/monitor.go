// Package load connects a run to the machine scheduler (design §4.8): it takes a lease for each job, samples what
// the job's containers use, and writes the metrics log. In observe mode it never delays or limits anything.
package load

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sample"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

// DefaultWeight is what a job with no declared weight and no history is admitted for. Proposed (design §4.8.4):
// the metrics log replaces it with measured p90s.
var DefaultWeight = sched.Pool{CPU: 1, Mem: 1 << 30}

// DefaultPoll is how often a running job's use is sampled.
const DefaultPoll = 5 * time.Second

// Monitor is one run's view of the machine.
type Monitor struct {
	Mode       userconfig.Mode
	Store      sched.Store
	MetricsDir string
	Repo, Sha  string // repo name (not path) and commit
	RunID      string
	Idem       string
	// Ceiling is the fraction of each pool admission may fill (0.85).
	Ceiling float64
	// Take reads the machine; Stats reads containers. Nil means none (then no peaks and no host figures).
	Take  func(context.Context) (sched.Sample, error)
	Stats func(context.Context) ([]sample.RunStat, error)
	Now   func() time.Time
	Poll  time.Duration
	// Queue is the longest a job waits for room in enforce mode (design §4.8.5); 0 means DefaultQueue.
	Queue time.Duration

	mu       sync.Mutex
	slots    map[string]*Slot
	peaks    map[string]sched.Pool // finished jobs' peaks
	boost    map[string]float64    // weight multipliers after a memory kill
	busy     bool                  // the host was over the ceiling at some sample during this run
	last     sched.Sample
	haveLast bool
	pollCtx  context.Context
	pollStop context.CancelFunc
	stop     chan struct{}
	done     chan struct{}
	closed   bool
}

func (m *Monitor) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Monitor) ceiling() float64 {
	if m.Ceiling > 0 {
		return m.Ceiling
	}
	return 0.85
}

// Enabled reports whether the monitor does anything.
func (m *Monitor) Enabled() bool { return m != nil && m.Mode != userconfig.Off }

// Slot is one job's lease and measurements.
type Slot struct {
	m      *Monitor
	job    string
	native bool
	h      *sched.Handle
	start  time.Time
	weight sched.Pool

	guessed bool
	entry   metrics.Line // the machine at admission
	filled  bool         // entry's machine figures are set (guarded by mu)
	vmCap   sched.Pool   // the Docker VM's size as admission saw it; container limits never exceed it

	fillMu   sync.Mutex // held for a whole fill, so Done can wait for one in progress
	mu       sync.Mutex
	peak     sched.Pool
	sawBusy  bool
	finished bool
}

var nameRe = func(run, job string) *regexp.Regexp {
	return regexp.MustCompile("^idem-" + regexp.QuoteMeta(run) + "-" + regexp.QuoteMeta(job) + `-\d+$`)
}

// Enter takes a lease for job. In observe mode it returns at once; whether enforce mode would have delayed the
// job is recorded in the job's metrics line. A nil Monitor, or mode off, returns a nil Slot (Done is then a no-op).
//
// In enforce mode Enter waits for room (calling wait with why while it does) and returns a *BusyError when none
// came within the queue limit, or ctx's error when the run was cancelled.
func (m *Monitor) Enter(ctx context.Context, job *config.Job, native bool, wait func(string)) (*Slot, error) {
	if !m.Enabled() {
		return nil, nil
	}
	weight, basis := m.weightFor(job)
	place := sched.InVM
	if native {
		place = sched.OnHost
	}
	s := &Slot{m: m, job: job.Name, native: native, weight: weight}
	s.guessed = !basis // a default guess is admitted for, never enforced as a container cap
	s.entry = metrics.Line{Kind: metrics.KindJob, Repo: m.Repo, Sha: m.Sha, Run: m.RunID, Job: job.Name, Idem: m.Idem,
		Mode: string(m.Mode), WeightCPU: weight.CPU, WeightMem: weight.Mem}
	var h *sched.Handle
	var err error
	if m.Enforcing() {
		var queued time.Duration
		h, queued, s.vmCap, err = m.admit(ctx, job.Name, place, weight, wait)
		if err != nil {
			var busy *BusyError
			if errors.As(err, &busy) {
				l := s.entry
				l.At, l.QueueMs, l.Outcome = m.now(), busy.Waited.Milliseconds(), sched.OutcomeBusy
				_ = metrics.Append(m.MetricsDir, l, l.At)
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, err
			}
			// The scheduler's own files failed (unwritable state dir...): never fail the gate for that. Run uncounted.
			return nil, nil
		}
		s.entry.QueueMs = queued.Milliseconds()
	} else if h, err = m.Store.Register(lock.Holder{PID: os.Getpid(), RunID: m.RunID, Repo: m.Repo, Sha: m.Sha, Job: job.Name}, place, weight); err != nil {
		return nil, nil // the lease is bookkeeping; a store that cannot be written must not stop a run
	}
	s.start = m.now()
	s.h = h
	m.mu.Lock()
	if m.slots == nil {
		m.slots = map[string]*Slot{}
	}
	m.slots[job.Name] = s
	last, have := m.last, m.haveLast
	m.mu.Unlock()
	m.Start()
	if have {
		s.fill(last) // never samples here: Enter must not delay the job
	}
	return s, nil
}

// fill records the machine as the job found it. The first sample taken after Enter does this when none was
// cached yet. Own lease is left out of the lease count and of "other".
func (s *Slot) fill(sm sched.Sample) {
	s.fillMu.Lock()
	defer s.fillMu.Unlock()
	s.mu.Lock()
	if s.filled || s.finished {
		s.mu.Unlock()
		return
	}
	e := s.entry // base fields never change; the machine figures are written back under the lock below
	s.mu.Unlock()
	var own string
	if s.h != nil {
		own = s.h.Lease().ID
	}
	var leases []sched.Lease
	for _, l := range s.m.Store.Leases() {
		if l.ID != own {
			leases = append(leases, l)
		}
	}
	place := sched.InVM
	if s.native {
		place = sched.OnHost
	}
	e.Leases, e.Load1, e.MemPressure, e.SwapBytesPerSec = len(leases), sm.Load1, sm.MemPressure, sm.SwapOutBytesPerSec
	if sm.HostCap.CPU > 0 && sm.HostCap.Mem > 0 {
		e.HostCPU = sm.Host.CPU / sm.HostCap.CPU
		e.HostMem = float64(sm.Host.Mem) / float64(sm.HostCap.Mem)
		hostO, _ := sched.Other(sm, leases)
		e.OtherCPU = hostO.CPU / sm.HostCap.CPU
		e.OtherMem = float64(hostO.Mem) / float64(sm.HostCap.Mem)
		s.noteBusy(e.HostCPU, e.HostMem)
	}
	if ok, why := sched.Decide(sm, leases, s.weight, place, s.m.ceiling()*100, s.m.now()); !ok {
		e.WouldDelay = why
	}
	s.mu.Lock()
	s.entry, s.filled = e, true // published together
	s.mu.Unlock()
}

func (s *Slot) noteBusy(cpu, mem float64) {
	if cpu > s.m.ceiling() || mem > s.m.ceiling() {
		s.mu.Lock()
		s.sawBusy = true
		s.mu.Unlock()
		s.m.mu.Lock()
		s.m.busy = true
		s.m.mu.Unlock()
	}
}

func (m *Monitor) weightFor(job *config.Job) (sched.Pool, bool) {
	var w sched.Pool
	basis := true // declared, or learned from at least one measured run
	if job.Weight != nil {
		w = sched.Pool{CPU: job.Weight.CPU, Mem: job.Weight.Mem}
	} else {
		w, basis = m.learnedWeight(job)
	}
	m.mu.Lock()
	f := m.boost[job.Name]
	m.mu.Unlock()
	if f > 1 {
		w.Mem = int64(float64(w.Mem) * f)
	}
	return w, basis
}

func (m *Monitor) learnedWeight(job *config.Job) (sched.Pool, bool) {
	lines, _ := metrics.Read(m.MetricsDir, m.now().Add(-metrics.Retention))
	var hist []sched.Pool
	for _, l := range lines {
		if l.Kind == metrics.KindJob && l.Repo == m.Repo && l.Job == job.Name && (l.PeakCPU > 0 || l.PeakMem > 0) {
			hist = append(hist, sched.Pool{CPU: l.PeakCPU, Mem: l.PeakMem})
		}
	}
	w := sched.LearnWeight(hist, DefaultWeight)
	if w.CPU < minWeight.CPU {
		w.CPU = minWeight.CPU
	}
	if w.Mem < minWeight.Mem {
		w.Mem = minWeight.Mem
	}
	return w, len(hist) > 0
}

// minWeight keeps a learned weight (and so a container limit) from becoming something Docker rejects.
var minWeight = sched.Pool{CPU: 0.5, Mem: 512 << 20}

// Start begins sampling (idempotent). Call it when the run begins so the first job finds a warm reading.
func (m *Monitor) Start() {
	if !m.Enabled() || (m.Take == nil && m.Stats == nil) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stop != nil || m.closed {
		return
	}
	m.stop, m.done = make(chan struct{}), make(chan struct{})
	m.pollCtx, m.pollStop = context.WithCancel(context.Background())
	every := m.Poll
	if every <= 0 {
		every = DefaultPoll
	}
	go func() {
		defer close(m.done)
		m.pollOnce()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-t.C:
				m.pollOnce()
			}
		}
	}()
}

func (m *Monitor) pollOnce() {
	ctx, cancel := context.WithTimeout(m.pollCtx, 20*time.Second)
	defer cancel()
	snapshot := func() []*Slot {
		m.mu.Lock()
		defer m.mu.Unlock()
		out := make([]*Slot, 0, len(m.slots))
		for _, s := range m.slots {
			out = append(out, s)
		}
		return out
	}
	if m.Take != nil {
		sm, _ := m.Take(ctx) // partial readings are kept; Decide names what is missing
		m.mu.Lock()
		m.last, m.haveLast = sm, true
		m.mu.Unlock()
		for _, s := range snapshot() {
			s.fill(sm)
			if sm.HostCap.CPU > 0 && sm.HostCap.Mem > 0 {
				s.noteBusy(sm.Host.CPU/sm.HostCap.CPU, float64(sm.Host.Mem)/float64(sm.HostCap.Mem))
			}
		}
	}
	if m.Stats != nil {
		if stats, err := m.Stats(ctx); err == nil {
			for _, s := range snapshot() {
				re := nameRe(m.RunID, s.job)
				var use sched.Pool
				for _, c := range stats {
					if re.MatchString(c.Name) {
						use.CPU += c.CPU
						use.Mem += c.Mem
					}
				}
				s.measured(use)
			}
		}
	}
}

func (s *Slot) measured(use sched.Pool) {
	s.mu.Lock()
	if use.CPU > s.peak.CPU {
		s.peak.CPU = use.CPU
	}
	if use.Mem > s.peak.Mem {
		s.peak.Mem = use.Mem
	}
	s.mu.Unlock()
	if s.h != nil {
		s.h.SetMeasured(use)
	}
}

// JobEnd is how a job finished.
type JobEnd struct {
	OK bool
	// Resource is an OOM kill or an out-of-space error.
	Resource bool
}

// Done releases the lease and writes the job's metrics line. Safe on a nil Slot.
func (s *Slot) Done(e JobEnd) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.mu.Unlock()
	s.fillMu.Lock()   // a fill that began before finished was set completes first
	s.fillMu.Unlock() //nolint:staticcheck // barrier only
	s.mu.Lock()
	peak, busy := s.peak, s.sawBusy
	l := s.entry
	s.mu.Unlock()
	if s.h != nil {
		s.h.Release()
	}
	s.m.mu.Lock()
	delete(s.m.slots, s.job)
	if s.m.peaks == nil {
		s.m.peaks = map[string]sched.Pool{}
	}
	s.m.peaks[s.job] = peak
	s.m.mu.Unlock()
	l.At = s.m.now()
	l.DurMs = l.At.Sub(s.start).Milliseconds()
	l.PeakCPU, l.PeakMem = peak.CPU, peak.Mem
	l.Outcome = sched.Classify(sched.Facts{OK: e.OK, ResourceExhausted: e.Resource, HostBusy: busy})
	_ = metrics.Append(s.m.MetricsDir, l, l.At)
}

// HostBusy reports whether the host was over the ceiling at any sample during this run.
func (m *Monitor) HostBusy() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.busy
}

// RunEnd is how the whole run finished.
type RunEnd struct {
	OK          bool
	Busy        bool // a job waited limits.queue and the run was refused
	DeadlineHit bool
	Resource    bool
	Passed      int
	Total       int
	Duration    time.Duration
}

// Stop ends sampling without writing anything (a run that never started). Idempotent; safe on a nil Monitor.
func (m *Monitor) Stop() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		if m.stop != nil {
			close(m.stop)
			m.pollStop() // an in-flight sample must not delay the end of the run
		}
	}
	done := m.done
	m.mu.Unlock()
	if done != nil {
		<-done
	}
}

// Finish stops sampling, writes the run's metrics line and returns the run's outcome class ("" when disabled).
func (m *Monitor) Finish(e RunEnd) string {
	if !m.Enabled() {
		return ""
	}
	m.Stop()
	m.mu.Lock()
	busy := m.busy
	m.mu.Unlock()
	out := sched.Classify(sched.Facts{OK: e.OK, Busy: e.Busy, DeadlineHit: e.DeadlineHit, ResourceExhausted: e.Resource, HostBusy: busy})
	l := metrics.Line{Kind: metrics.KindRun, Repo: m.Repo, Sha: m.Sha, Run: m.RunID, Idem: m.Idem, Mode: string(m.Mode),
		Outcome: out, DurMs: e.Duration.Milliseconds(), JobsPassed: e.Passed, JobsTotal: e.Total, At: m.now()}
	_ = metrics.Append(m.MetricsDir, l, l.At)
	return out
}

// Describe is a one-line summary for logs.
func (m *Monitor) Describe() string {
	return fmt.Sprintf("scheduler %s, ceiling %.0f%%", m.Mode, m.ceiling()*100)
}

func (s *Slot) isFilled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.filled
}

// Peak is a finished job's peak container use (zero when unknown). Safe on a nil Monitor.
func (m *Monitor) Peak(job string) sched.Pool {
	if m == nil {
		return sched.Pool{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peaks[job]
}
