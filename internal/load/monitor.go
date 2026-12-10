// Package load connects a run to the machine scheduler (design §4.8): it takes a lease for each job, samples what
// the job's containers use, and writes the metrics log. In observe mode it never delays or limits anything.
package load

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sample"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

// DefaultWeight is the memory ask of a job with no declared weight and no history. Proposed (design §4.8.4): the
// metrics log replaces it with the measured p90 of its peaks. A job asks for no CPU since 0.4.
var DefaultWeight = sched.Pool{Mem: 1 << 30}

// DefaultPoll is how often a running job's use is sampled.
const DefaultPoll = 5 * time.Second

// LaneLight is the lane a light job's line records (design §4.8.4). A job line with a lane reads with the 0.4 rules,
// also from a development build (the replay test).
const LaneLight = string(sched.Light)

// What a job line's waitedFor names (design §4.8.9): the last thing the job waited for, or in observe would have.
const (
	WaitedMem   = "mem"
	WaitedHeavy = "heavy"
)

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
	// HeavyLane is how many heavy jobs may run at once on this machine (design §4.8.8); 0 means 1.
	HeavyLane int
	// AdmitAlways makes jobs wait for room as in enforce, whatever Mode is (but not when it is off: the hub's app turns
	// an off into an observe before it gets here, app.runMonitor). The hub sets it: queueing is its job (hub plan 4.6). Container limits and IDEM_CPUS still follow Mode, so in observe there are none.
	AdmitAlways bool
	// NoQueueLimit removes the limit on a wait for room and on a wait for an exclusive lock: a job waits as long as it
	// takes, and only the run's own end stops it. The hub sets it: a queued run has no push to hold up.
	NoQueueLimit bool
	// HeavyGate, when set, is the hub's own order for the heavy lane (hub plan 4.1): a heavy job asks it for the turn
	// before it takes a ticket in the store, so the hub keeps at most one heavy ticket there and decides which of its
	// runs uses it. Nil, the sync run's value, leaves every heavy job in the store's FIFO.
	HeavyGate HeavyGate
	// Leaser, when set, is the hub's lease for a host command's jobs (`idem lock`, `idem run --native`; hub plan 12.1): every
	// job asks it before it asks the store, a heavy one waits there for its turn on the hub's heavy lane, and the lease is
	// kept until the job is done. The job still takes its own ticket and lease in the store, so old idem binaries see it.
	// Nil, or a Leaser that has no hub to use, leaves the job as it was.
	Leaser Leaser

	mu       sync.Mutex
	slots    map[string]*Slot
	peaks    map[string]sched.Pool // finished jobs' peaks
	boost    map[string]float64    // memory multipliers after a memory kill
	admitted map[string]Admitted   // finished jobs' admissions
	used     map[string]Usage      // finished jobs' CPU use
	busy     bool                  // the host was over the ceiling at some sample during this run
	// verdicts is each job's verdict, as its line records it. A later attempt replaces an earlier one's.
	verdicts map[string]sched.Verdict
	last     sched.Sample
	haveLast bool
	lastAt   time.Time // when last was taken (m.now)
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

func (m *Monitor) heavyWidth() int { return max(m.HeavyLane, 1) }

// Admitted is what a job asked for, what it got and the state of the machine when it started (design §4.8.9).
type Admitted struct {
	// Ask is what the job asks for: its memory, the only thing admitted on (design §4.8.3). Its CPU is always 0.
	Ask sched.Pool
	// OtherCPU is the host's other load in cores, for the record.
	OtherCPU float64
	QueueMs  int64
	// Native is a native run or `idem lock`. Guessed is a memory ask from no declaration and no history.
	Native, Guessed bool
	// Lane is the job's lane (design §4.8.4). Quota is the --cpus a heavy container runs under in enforce: 0 when
	// that is the whole VM (no --cpus), and for any other job. IdemCPUs is the IDEM_CPUS its steps get: enforce,
	// container jobs only, else 0.
	Lane     sched.Lane
	Quota    float64
	IdemCPUs int
}

// Admission is what job was admitted for, also after it is done, for the run's records. False when it never had a
// slot. Safe on a nil Monitor.
func (m *Monitor) Admission(job string) (Admitted, bool) {
	if m == nil {
		return Admitted{}, false
	}
	m.mu.Lock()
	s := m.slots[job]
	a, ok := m.admitted[job]
	m.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.adm, true
	}
	return a, ok
}

// HeavyGate gives out the turn on the heavy lane to the heavy jobs of one process (the hub's runs).
type HeavyGate interface {
	// Turn blocks until it is the turn of job, and tells wait why it waits. The turn lasts until release is called.
	// It returns ctx's error when the wait is cancelled. Any other error means the gate cannot be used: the job then
	// goes to the store's line without a turn.
	Turn(ctx context.Context, job string, wait func(string)) (release func(), err error)
}

// Leaser gives out the hub's leases to the jobs of one host process.
type Leaser interface {
	// Lease asks for job's lease and, for a heavy one, waits for its turn (telling wait why). mem is the job's memory ask
	// in bytes. release gives the lease back and may be called more than once. A nil release with a nil error means no
	// hub could be used and the job goes on without. The only error is ctx's.
	Lease(ctx context.Context, job string, lane sched.Lane, mem int64, wait func(string)) (release func(), err error)
}

// TurnStarter is implemented by a HeavyGate that wants to know when the job it gave a turn has its ticket and starts, as
// against when the turn was given: the hub counts a repo's last heavy turn from the start.
type TurnStarter interface {
	TurnStarted(job string)
}

// Slot is one job's lease and measurements.
type Slot struct {
	m      *Monitor
	gate   func() // gives back the hub's turn; nil without one
	job    string
	native bool
	h      *sched.Handle
	start  time.Time
	ask    sched.Pool // what the job wants: its memory
	lane   sched.Lane
	dec    sched.Decision
	adm    Admitted // guarded by mu
	// idemCPUs is the IDEM_CPUS the job's steps get (enforce, a container job), else 0.
	idemCPUs int

	guessed bool
	entry   metrics.Line // the machine at admission
	filled  bool         // entry's machine figures are set (guarded by mu)
	vmCap   sched.Pool   // the Docker VM's size as admission saw it; container limits never exceed it

	fillMu   sync.Mutex // held for a whole fill, so Done can wait for one in progress
	mu       sync.Mutex
	peak     sched.Pool
	cpus     []float64 // every CPU sample, in cores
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
	ask, basis := m.weightFor(job)
	lane := m.laneFor(job)
	place := sched.InVM
	if native {
		place = sched.OnHost
	}
	s := &Slot{m: m, job: job.Name, native: native, ask: ask, lane: lane}
	s.guessed = !basis // a guessed memory ask is admitted for, never enforced as a container limit
	s.entry = metrics.Line{Kind: metrics.KindJob, Repo: m.Repo, Sha: m.Sha, Run: m.RunID, Job: job.Name, Idem: m.Idem,
		Mode: string(m.Mode), Native: native, Lane: string(lane), LaneDeclared: job.Heavy != nil, WeightMem: ask.Mem}
	s.adm = Admitted{Ask: ask, Native: native, Guessed: !basis, Lane: lane}
	var h *sched.Handle
	var err error
	if m.Leaser != nil { // before the store: the hub's order comes first, as a run's turn does
		lctx, lcancel := m.leaseCtx(ctx)
		hubStart := m.now()
		rel, lerr := m.Leaser.Lease(lctx, job.Name, lane, ask.Mem, wait)
		ranOut := ctx.Err() == nil && errors.Is(lctx.Err(), context.DeadlineExceeded)
		lcancel() // a granted lease does not depend on lctx
		switch {
		case lerr != nil && ranOut && m.Enforcing():
			// The same refusal the store's queue limit gives (exit 3), not a hang behind the hub's line.
			return nil, m.newBusy(m.now().Sub(hubStart), "waiting for the hub's turn on the heavy lane")
		case lerr != nil && ranOut:
			rel = nil // observe: the hub's line was too long to wait for; the job goes on with the files alone
		case lerr != nil:
			return nil, lerr
		}
		if rel != nil {
			var once sync.Once
			s.gate = func() { once.Do(rel) }
		}
	}
	if m.Queueing() {
		var a admission
		turn, terr := m.takeTurn(ctx, lane, job.Name, wait)
		if terr != nil {
			s.giveBackTurn()
			return nil, terr
		}
		if turn != nil {
			s.gate = turn
		}
		a, err = m.admit(ctx, job.Name, place, lane, ask, wait)
		if err != nil {
			s.giveBackTurn()
			var busy *BusyError
			if errors.As(err, &busy) {
				l := s.entry
				l.At, l.QueueMs, l.Outcome = m.now(), busy.Waited.Milliseconds(), sched.OutcomeBusy
				l.OtherBelowFloor, l.WaitedFor = busy.OtherBelowMem, a.waitedFor
				m.judged(job.Name, sched.Judge(FactsFromLine(l))) // not tested: it never ran
				_ = metrics.Append(m.MetricsDir, l, l.At)
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, err
			}
			// The scheduler's own files failed (unwritable state dir...): never fail the gate for that. Run uncounted.
			return nil, nil
		}
		h, s.vmCap, s.dec = a.h, a.vm, a.dec
		s.entry.QueueMs, s.entry.WaitedFor = a.queued.Milliseconds(), a.waitedFor
		s.entry.OtherBelowFloor = s.dec.OtherBelowMem
		s.adm.OtherCPU, s.adm.QueueMs = s.dec.OtherCPU, s.entry.QueueMs
		if !native && m.Enforcing() { // the limits follow the user's setting, not the hub's queueing
			s.idemCPUs = a.idemCPUs
			s.adm.IdemCPUs, s.entry.IdemCPUs = a.idemCPUs, a.idemCPUs
			s.adm.Quota = s.cpuLimit()
			s.entry.GrantCPU = s.adm.Quota
		}
	} else {
		m.mu.Lock()
		last, have := m.last, m.haveLast
		m.mu.Unlock()
		var capCPU float64 // the cap an older reader sees on a heavy lease; unknown before the first sample
		if have {
			capCPU = sched.LaneCap(last, m.ceiling()*100)
		}
		who := lock.Holder{PID: os.Getpid(), RunID: m.RunID, Repo: m.Repo, Sha: m.Sha, Job: job.Name, Version: m.Idem}
		if h, err = m.Store.RegisterLane(who, place, lane, ask.Mem, capCPU); err != nil {
			s.giveBackTurn()
			return nil, nil // the lease is bookkeeping; a store that cannot be written must not stop a run
		}
	}
	s.start = m.now()
	s.h = h
	if st, ok := m.HeavyGate.(TurnStarter); ok && s.gate != nil {
		st.TurnStarted(job.Name)
	}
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

// takeTurn asks the hub's gate for the heavy lane. It returns a release that is safe to call more than once, or nil
// when there is no gate or the job is light. A cancelled ctx is the only error; a gate that fails otherwise is left
// out, so a fault in the hub's order cannot fail a gate (the job takes its place in the store's line instead).
func (m *Monitor) takeTurn(ctx context.Context, lane sched.Lane, job string, wait func(string)) (func(), error) {
	if m.HeavyGate == nil || lane != sched.Heavy {
		return nil, nil
	}
	rel, err := m.HeavyGate.Turn(ctx, job, wait)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, nil
	}
	var once sync.Once
	return func() { once.Do(rel) }, nil
}

// giveBackTurn releases the hub's turn, if the slot has one.
func (s *Slot) giveBackTurn() {
	if s.gate != nil {
		s.gate()
	}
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
	e.HostCapCPU, e.HostCapMem, e.VMCapCPU, e.VMCapMem = sm.HostCap.CPU, sm.HostCap.Mem, sm.VMCap.CPU, sm.VMCap.Mem
	d := sched.Admission(sm, leases, s.ask.Mem, s.lane, place, s.m.ceiling()*100, s.m.heavyWidth(), s.m.now())
	if !d.OK {
		e.WouldDelay = d.Why
	}
	s.mu.Lock()
	if !s.m.Queueing() { // when jobs queue, the admission's own decision was recorded at Enter
		// Observe never delays anything: it records what enforce would have waited for (design §4.8.8).
		e.OtherBelowFloor = d.OtherBelowMem
		if !d.OK {
			e.WaitedFor = waitedForKind(d.Kind)
		}
		s.adm.OtherCPU = d.OtherCPU
	}
	if !s.m.Enforcing() && !s.native && sm.VMCap.CPU > 0 {
		// Without enforce no container is limited: the line records the IDEM_CPUS enforce would have set. Enforce
		// admits no container without a VM reading.
		e.IdemCPUs = sched.IdemCPUs(sm, leases, s.m.ceiling()*100)
	}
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
		// A declared weight pins the memory; its cpu, if any, is read and ignored (design §4.8.4).
		w = sched.Pool{Mem: job.Weight.Mem}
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

// laneFor is a job's lane (design §4.8.4): its `heavy:`, else heavy when the median CPU work of its last 10 passed
// container runs (sched.HeavyByWork) is at least sched.HeavyWork, else light. Only a passed run did all its work: a
// failed one, or one a clock, a signal or a hang stopped, did only part. A native run or `idem lock` is left out
// (design §4.8.7: a native run takes the lane of the job's container runs). A line without workCpu (older than 0.3.2)
// counts its mean CPU times its duration, and is left out with no mean.
func (m *Monitor) laneFor(job *config.Job) sched.Lane {
	if job.Heavy != nil {
		if *job.Heavy {
			return sched.Heavy
		}
		return sched.Light
	}
	lines, _ := metrics.Read(m.MetricsDir, m.now().Add(-metrics.Retention))
	var works []float64
	for _, l := range lines {
		if l.Kind != metrics.KindJob || l.Repo != m.Repo || l.Job != job.Name || l.Native || !passedWhole(l) {
			continue
		}
		switch {
		case l.WorkCPU > 0:
			works = append(works, l.WorkCPU)
		case l.CPUMean > 0:
			works = append(works, l.CPUMean*float64(l.DurMs)/1000)
		}
	}
	if sched.HeavyByWork(works) {
		return sched.Heavy
	}
	return sched.Light
}

// passedWhole reports whether a job line is a run that passed and did all its work: nothing stopped it, it did not
// hang, and the run did not mark it as never started or cut short.
func passedWhole(l metrics.Line) bool {
	return l.Outcome == sched.OutcomePass && l.Stop == "" && !l.Hung && !l.NotStarted && !l.Cancelled && !l.TimedOut
}

// waitedForKind is what a waiting kind from sched.Admission names in a job line's waitedFor: the heavy slot, else
// memory (memory, pressure, swap, an oversized ask, or no reading of it).
func waitedForKind(kind string) string {
	if kind == sched.KindLane {
		return WaitedHeavy
	}
	return WaitedMem
}

// waitedForNote is what a waiter's note names in waitedFor: the heavy lane (the slot, or the heavy tickets ahead), or
// memory (a light head waiting for it, or the light tickets ahead of a job waiting behind that head). The spacing
// between admissions names nothing: "" keeps what was named before.
func waitedForNote(why string) string {
	switch {
	case strings.HasPrefix(why, sched.HeavyQueuedPrefix):
		return WaitedHeavy
	case strings.HasPrefix(why, sched.SpacingPrefix):
		return ""
	}
	return WaitedMem
}

// WaitingFor is what a job waits for after the waiter's note why, given prev, what it waited for before; for a
// message when the run ends first (design §4.8.5): "the heavy lane behind gamma e2e @ 3f1c2ab", "its turn, queued
// behind gamma unit @ 3f1c2ab" or "memory: vm mem: …". A holder's age and the queue position are left out: the note
// may be 30 s old. The spacing between admissions is named only when the job waited for nothing else.
func WaitingFor(prev, why string) string {
	switch {
	case strings.HasPrefix(why, sched.HeavyQueuedPrefix):
		return "the heavy lane behind " + holderOf(strings.TrimPrefix(why, sched.HeavyQueuedPrefix))
	case strings.HasPrefix(why, sched.QueuedPrefix):
		return "its turn, queued behind " + holderOf(strings.TrimPrefix(why, sched.QueuedPrefix))
	case strings.HasPrefix(why, sched.SpacingPrefix):
		if prev != "" {
			return prev
		}
		return "admission, spaced " + strings.TrimPrefix(why, sched.SpacingPrefix)
	}
	return "memory: " + why
}

// holderOf is the holder a queue note names, without its age and the position: "gamma e2e @ 3f1c2ab (2m10s),
// position 2" gives "gamma e2e @ 3f1c2ab".
func holderOf(s string) string {
	for _, cut := range []string{" (", ", position"} {
		if i := strings.Index(s, cut); i >= 0 {
			s = s[:i]
		}
	}
	return s
}

// learnedWeight is the memory ask learned from the job's last runs (sched.LearnMem), and whether any measured run
// gave a basis. Only memory is learned: a job's CPU is not asked for since 0.4 (design §4.8.4).
func (m *Monitor) learnedWeight(job *config.Job) (sched.Pool, bool) {
	lines, _ := metrics.Read(m.MetricsDir, m.now().Add(-metrics.Retention))
	var mems []int64
	for _, l := range lines {
		if l.Kind == metrics.KindJob && l.Repo == m.Repo && l.Job == job.Name && !l.Cancelled && !l.NotStarted && (l.PeakCPU > 0 || l.PeakMem > 0) {
			mems = append(mems, l.PeakMem)
		}
	}
	w := sched.Pool{Mem: sched.LearnMem(mems, DefaultWeight.Mem)}
	if w.Mem < minWeight.Mem {
		w.Mem = minWeight.Mem
	}
	return w, len(mems) > 0
}

// cpuStats is the mean and the nearest-rank p90 of a job's CPU samples.
func cpuStats(samples []float64) (mean, p90 float64) {
	if len(samples) == 0 {
		return 0, 0
	}
	var sum float64
	for _, c := range samples {
		sum += c
	}
	return sum / float64(len(samples)), sched.P90(samples)
}

// minWeight keeps a learned memory ask (and so a container limit) from becoming something Docker rejects.
var minWeight = sched.Pool{Mem: 512 << 20}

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
		// Partial readings are kept here; Admission names what is missing. A whole one is also kept in the store's
		// Readings, with the leases read before it, for this run's waiters (design §4.8.3).
		r, _ := m.Store.Read(ctx, m.Take)
		sm := r.Sample
		m.mu.Lock()
		m.last, m.haveLast, m.lastAt = sm, true, m.now()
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
	s.cpus = append(s.cpus, use.CPU)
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

// JobEnd is how a job finished: the facts its verdict is judged from (sched.Judge, design §4.8.9). Done writes each
// to the job's line and the line's outcome from Judge, so the line can be judged again (the replay test).
type JobEnd struct {
	// OK: the job passed. With Exit nil it stands for exit 0: `idem lock` gives only that.
	OK bool
	// Exit is the step's own exit code when the job's last step exited by itself; nil when something else ended it
	// (a stop, a memory kill, idem or Docker).
	Exit *int
	// Resource: a container was killed for memory (the line's oom).
	Resource bool
	// NotStarted and Cancelled mark a job the run stopped (design §4.8.5). The line carries the mark and the job
	// does not turn the run load-affected.
	NotStarted, Cancelled bool
	// TimedOut: the job's timeout or the run deadline stopped it while it worked (design §4.8.10).
	TimedOut bool
	// Stop is what stopped the job before it could give a verdict: "timeout", "run-deadline", "interrupt" or
	// "no-progress". Empty for a job that ended by itself.
	Stop string
	// Net: the job can reach the network. Hung: the hang rule stopped it (design §4.8.6). IdemErr: idem or Docker
	// failed, not the command. CouldNotStart: Docker could not start a container (design §7.1). Attempt is 1 for the
	// retry after a memory kill.
	Net, Hung, IdemErr, CouldNotStart bool
	Attempt                           int
}

// Usage is the CPU a finished job used, from the samples taken while it ran. Samples is 0 when none was taken, and
// then CPU and Work are unknown. Cores is the size of the pool the job ran in (the Docker VM for a container, the
// host for a native run), 0 when unknown.
type Usage struct {
	CPU     float64 // mean cores
	Work    float64 // core-seconds
	Cores   float64
	Samples int
}

// Usage is what a finished job used. Safe on a nil Monitor.
func (m *Monitor) Usage(job string) Usage {
	if m == nil {
		return Usage{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.used[job]
}

// SetPGID records a host command's process group in the slot's lease (`idem lock`): a heavy lock lease whose idem
// is gone is stale, and the next waiter stops that group (design §4.8.7). Safe on a nil Slot.
func (s *Slot) SetPGID(pgid int) {
	if s != nil && s.h != nil {
		s.h.SetPGID(pgid)
	}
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
	peak, busy, cpus := s.peak, s.sawBusy, s.cpus
	l, adm := s.entry, s.adm
	s.mu.Unlock()
	if s.native {
		cpus = nil // no container: polling read 0 for it, which says nothing of the CPU its processes used
	}
	if s.h != nil {
		s.h.Release()
	}
	s.giveBackTurn() // after the lease: the next run asks the store only once this one's ticket is gone
	s.m.mu.Lock()
	delete(s.m.slots, s.job)
	if s.m.peaks == nil {
		s.m.peaks = map[string]sched.Pool{}
	}
	s.m.peaks[s.job] = peak
	if s.m.admitted == nil {
		s.m.admitted = map[string]Admitted{}
	}
	s.m.admitted[s.job] = adm
	s.m.mu.Unlock()
	l.At = s.m.now()
	l.DurMs = l.At.Sub(s.start).Milliseconds()
	l.PeakCPU, l.PeakMem = peak.CPU, peak.Mem
	l.CPUMean, l.CPUP90 = cpuStats(cpus)
	if len(cpus) > 0 {
		l.WorkCPU = l.CPUMean * float64(l.DurMs) / 1000
	}
	l.NotStarted, l.Cancelled, l.TimedOut, l.Stop = e.NotStarted, e.Cancelled, e.TimedOut, e.Stop
	l.Exit = e.Exit
	if l.Exit == nil && e.OK {
		l.Exit = new(int)
	} else if l.Exit != nil {
		code := *l.Exit
		l.Exit = &code
	}
	l.Net, l.Hung, l.OOM, l.IdemErr, l.CouldNotStart, l.Attempt = e.Net, e.Hung, e.Resource, e.IdemErr, e.CouldNotStart, e.Attempt
	// The verdict is Judge of the facts the line records, so the line can be judged again and say the same.
	v := sched.Judge(FactsFromLine(l))
	cores := l.VMCapCPU
	if s.native || cores == 0 {
		cores = l.HostCapCPU
	}
	s.m.mu.Lock()
	if s.m.used == nil {
		s.m.used = map[string]Usage{}
	}
	s.m.used[s.job] = Usage{CPU: l.CPUMean, Work: l.WorkCPU, Cores: cores, Samples: len(cpus)}
	s.m.mu.Unlock()
	s.m.judged(s.job, v)
	l.Outcome = outcome(v, sched.Facts{HostBusy: busy})
	_ = metrics.Append(s.m.MetricsDir, l, l.At)
}

// judged records job's verdict for the run's fold. A later attempt replaces an earlier one's.
func (m *Monitor) judged(job string, v sched.Verdict) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.verdicts == nil {
		m.verdicts = map[string]sched.Verdict{}
	}
	m.verdicts[job] = v
}

// outcome is the metrics log's class for a verdict (design §4.8.9). Only labels are added: a failure is
// cancelled-deadline when limits.run ended its run, else load-affected when the host was over the ceiling, else
// gate; a run not tested because the machine stayed busy is machine-busy.
func outcome(v sched.Verdict, f sched.Facts) string {
	switch v {
	case sched.VerdictPass:
		return sched.OutcomePass
	case sched.VerdictResource:
		return sched.OutcomeResource
	case sched.VerdictFailure:
		switch {
		case f.DeadlineHit:
			return sched.OutcomeCancelledDead
		case f.HostBusy:
			return sched.OutcomeLoadAffected
		}
		return sched.OutcomeGate
	}
	if f.Busy {
		return sched.OutcomeBusy
	}
	return sched.OutcomeNotTested
}

// FactsFromLine reads the facts a 0.4 job line records, so its verdict can be judged again (design §4.8.9, the
// replay test). It is a straight read: Started is the line's not-started mark turned around, StartFailed its
// could-not-start mark, and every other fact its own field. A line older than 0.4 records no exit, no hang and no
// could-not-start mark; this does not guess them.
func FactsFromLine(l metrics.Line) sched.JobFacts {
	f := sched.JobFacts{Mode: l.Mode, Started: !l.NotStarted, StartFailed: l.CouldNotStart, Stop: l.Stop, Hung: l.Hung,
		Net: l.Net, OOM: l.OOM, IdemError: l.IdemErr, Cancelled: l.Cancelled}
	if l.Exit != nil {
		code := *l.Exit
		f.Exit = &code
	}
	return f
}

// HostFresh is how old the last host sample may be for HostCalm: twice the longest interval the hang rule allows
// between its own reads. Sampling every 5 s, an older sample means the host or idem stalled. Proposed (design §4.8.6).
const HostFresh = 30 * time.Second

// HostCalm reports whether the host's last sample shows memory pressure below critical and swap-out within the
// admission gate (design §4.8.6, condition 5). A missing sample, or one older than HostFresh, is not calm. With no
// host sampler (Take nil), or no scheduler, there is nothing to read: calm. Safe on a nil Monitor.
func (m *Monitor) HostCalm() bool {
	if !m.Enabled() || m.Take == nil {
		return true
	}
	m.mu.Lock()
	last, have, at := m.last, m.haveLast, m.lastAt
	m.mu.Unlock()
	if !have || m.now().Sub(at) > HostFresh {
		return false
	}
	return last.MemPressure < sched.CriticalPressure && last.SwapOutBytesPerSec <= sched.SwapBlockBytesPerSec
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

// RunEnd is how the whole run finished, as the caller saw it. Finish folds the run's class from its jobs' verdicts
// (fold); these say only what the jobs' lines cannot.
type RunEnd struct {
	OK   bool // the run passed
	Busy bool // a job waited limits.queue and the run was refused
	// Stop is what stopped a not-tested run: "timeout", "run-deadline" or "interrupt"; empty otherwise.
	Stop        string
	DeadlineHit bool // limits.run ended the run: a failed run is cancelled-deadline
	Passed      int
	Total       int
	// NotStarted counts jobs that never started because the run ended first.
	NotStarted int
	Duration   time.Duration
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
	v := fold(e, slices.Collect(maps.Values(m.verdicts)))
	m.mu.Unlock()
	out := outcome(v, sched.Facts{Busy: e.Busy, DeadlineHit: e.DeadlineHit, HostBusy: busy})
	l := metrics.Line{Kind: metrics.KindRun, Repo: m.Repo, Sha: m.Sha, Run: m.RunID, Idem: m.Idem, Mode: string(m.Mode),
		Outcome: out, Stop: e.Stop, DurMs: e.Duration.Milliseconds(), JobsPassed: e.Passed, JobsTotal: e.Total, JobsNotStarted: e.NotStarted, At: m.now()}
	_ = metrics.Append(m.MetricsDir, l, l.At)
	return out
}

// fold is a run's verdict from its jobs' verdicts (the last attempt of each), as the replay test folds a run line.
// The order keeps the run classes of 0.3.2:
//   - a signal, or a refusal for room, makes the run not tested whatever its jobs said (design §7.1; §4.8.5:
//     machine-busy);
//   - else a memory kill makes it a resource run, also beside a failure; else any failure fails it;
//   - else a job not tested, a job that never started or has no verdict, a stop, or a run the caller did not pass
//     makes it not tested: a run with a job that never ran is never a pass (design §4.8.5);
//   - else it passed. A run with nothing left to run (a reuse) passes.
func fold(e RunEnd, jobs []sched.Verdict) sched.Verdict {
	switch {
	case e.Stop == stopInterrupt, e.Busy:
		return sched.VerdictNotTested
	case slices.Contains(jobs, sched.VerdictResource):
		return sched.VerdictResource
	case slices.Contains(jobs, sched.VerdictFailure):
		return sched.VerdictFailure
	case slices.Contains(jobs, sched.VerdictNotTested), e.NotStarted > 0, e.Total > len(jobs), e.Stop != "", !e.OK:
		return sched.VerdictNotTested
	}
	return sched.VerdictPass
}

// stopInterrupt is a run's stop when a signal ended it (runner.StopInterrupt).
const stopInterrupt = "interrupt"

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
