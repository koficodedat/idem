package load

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

// DefaultQueue is how long enforce mode waits for room when nothing else says (design §4.8.5, Proposed).
const DefaultQueue = 15 * time.Minute

// BusyHolder is who held the machine when a run gave up waiting.
type BusyHolder struct {
	Repo, Sha, Job string
	Age            time.Duration
}

// BusyError means a job waited limits.queue and never got the machine. It is the run's refusal, not a failed
// gate: the push stays blocked, nothing is recorded as a failure and no pass is written (design §4.8.5).
type BusyError struct {
	Waited  time.Duration
	Why     string // the last reason admission gave
	Holders []BusyHolder
	// Estimate is when the soonest holder should finish, from its typical duration; 0 when unknown.
	Estimate time.Duration
	// What admission last saw for the job: its ask and floor, the other load in each pool, and whether other load
	// alone leaves less than the floor. Zero when unknown (a wait for a lock).
	Ask                sched.Pool
	Floor              float64
	OtherHost, OtherVM sched.Pool
	OtherBelowFloor    bool
	inVM               bool // a container job: the VM's other load is named too
	otherMem           bool // other load leaves too little memory, not too little CPU
}

func (e *BusyError) Error() string { return e.Facts() + ". Push again in a few minutes." }

// Facts is the message without its advice: for a run that ended for another reason, where a push again would not
// help.
func (e *BusyError) Facts() string {
	var b strings.Builder
	fmt.Fprintf(&b, "machine busy: waited %s and the machine never had room", e.Waited.Round(time.Second))
	if e.Why != "" {
		fmt.Fprintf(&b, " (%s)", e.Why)
	}
	if e.Ask.CPU > 0 {
		fmt.Fprintf(&b, "; other load: host %.1f cores %.1f GiB", e.OtherHost.CPU, gibs(e.OtherHost.Mem))
		if e.inVM {
			fmt.Fprintf(&b, ", vm %.1f cores %.1f GiB", e.OtherVM.CPU, gibs(e.OtherVM.Mem))
		}
		switch {
		case e.Floor <= 0: // admission refused before it worked out a floor (critical memory pressure, no reading)
			fmt.Fprintf(&b, "; this job asks %.1f cores", e.Ask.CPU)
		case e.Floor >= e.Ask.CPU-1e-9:
			fmt.Fprintf(&b, "; this job needs %.1f cores", e.Ask.CPU)
		default:
			fmt.Fprintf(&b, "; this job needs at least %s cores (asks %.1f)", sched.ShowFloor(e.Floor, 0), e.Ask.CPU)
		}
		switch {
		case e.OtherBelowFloor && e.otherMem:
			fmt.Fprintf(&b, ", and other load alone leaves less than its %.1f GiB of memory, so no idem job ending lets it in", gibs(e.Ask.Mem))
		case e.OtherBelowFloor:
			b.WriteString(", and other load alone leaves less than that, so no idem job ending lets it in")
		}
	}
	if len(e.Holders) > 0 {
		var hs []string
		for _, h := range e.Holders {
			s := h.Repo
			if h.Job != "" {
				s += " " + h.Job
			}
			if h.Sha != "" {
				s += " @ " + short(h.Sha)
			}
			hs = append(hs, fmt.Sprintf("%s (%s)", s, h.Age.Round(time.Second)))
		}
		fmt.Fprintf(&b, "; running now: %s", strings.Join(hs, ", "))
	}
	if e.Estimate > 0 {
		fmt.Fprintf(&b, "; room may free in about %s", e.Estimate.Round(time.Minute))
	}
	return b.String()
}

// ResourceError means a job's container was killed for memory twice: once at its weight and once at 1.5 times
// it. The run ends with exit 3 and the job's peaks (design §4.8.6).
type ResourceError struct {
	Job       string
	PeakMem   int64
	PeakCPU   float64
	LimitMem  int64
	Attempts  int
	Exhausted string // what ran out
}

func (e *ResourceError) Error() string {
	return fmt.Sprintf("job %s was killed for %s %d times (peak %s, last limit %s, peak %.1f cpu). Give it a larger `weight:` in .idem.yml or free memory on this machine",
		e.Job, e.Exhausted, e.Attempts, fmtGiB(e.PeakMem), fmtGiB(e.LimitMem), e.PeakCPU)
}

// Enforcing reports whether jobs wait for room.
func (m *Monitor) Enforcing() bool { return m != nil && m.Mode == userconfig.Enforce }

func (m *Monitor) queueLimit() time.Duration {
	if m.Queue > 0 {
		return m.Queue
	}
	return DefaultQueue
}

// admit waits for room for a job, up to the queue limit. wait receives why the job is waiting. It returns the
// lease, how long the job queued, the Docker VM's size and the decision that admitted it.
func (m *Monitor) admit(ctx context.Context, job string, place sched.Place, ask sched.Pool, wait func(string)) (*sched.Handle, time.Duration, sched.Pool, sched.Decision, error) {
	who := lock.Holder{PID: os.Getpid(), RunID: m.RunID, Repo: m.Repo, Sha: m.Sha, Job: job}
	started := m.now()
	qctx, cancel := context.WithTimeout(ctx, m.queueLimit())
	defer cancel()
	// The free figure and the capped floor go through the store so the ticket, and so `idem status`, carries them too.
	// Both take m.mu, and nothing holds m.mu while taking the admit lock, so the lock order is safe.
	st := m.Store
	st.Decorate = func(why string) string { return why + m.freeNote(why, place, ask) }
	st.CapFloor = m.capFloor
	tk, err := st.TicketForAsk(qctx, who, place, ask)
	if err != nil {
		return nil, 0, sched.Pool{}, sched.Decision{}, m.busyOrErr(ctx, qctx, err, started, "")
	}
	var last string
	var vm sched.Pool
	var dec sched.Decision
	var seen *seenAdmission // what the last decision saw, for a refusal's message
	decide := func(sm sched.Sample, leases []sched.Lease) sched.Decision {
		d := sched.GrantAdmission(sm, leases, ask, place, m.ceiling()*100, m.now())
		if d.OK {
			vm, dec = sm.VMCap, d
		}
		seen = &seenAdmission{sm, leases, d}
		return d
	}
	h, err := st.AdmitAs(qctx, tk, place, ask, decide, func(why string) {
		last = why
		if wait != nil {
			wait(why)
		}
	})
	if err != nil {
		err = m.busyOrErr(ctx, qctx, err, started, last)
		var busy *BusyError
		if errors.As(err, &busy) {
			m.addFigures(busy, ask, place, seen)
		}
		return nil, 0, sched.Pool{}, sched.Decision{}, err
	}
	return h, m.now().Sub(started), vm, dec, nil
}

// seenAdmission is a sample, the leases and the decision admission made from them.
type seenAdmission struct {
	sm     sched.Sample
	leases []sched.Lease
	d      sched.Decision
}

// addFigures puts what admission last saw for the job into its refusal: the ask, the floor and the other load
// (design §4.8.5). A job that never reached the head of the queue had no decision of its own: the monitor's last
// cached sample stands in. With neither, the refusal says only what it said before.
func (m *Monitor) addFigures(busy *BusyError, ask sched.Pool, place sched.Place, seen *seenAdmission) {
	if seen == nil {
		m.mu.Lock()
		sm, have := m.last, m.haveLast
		m.mu.Unlock()
		if !have {
			return
		}
		leases := m.Store.Leases()
		seen = &seenAdmission{sm, leases, sched.GrantAdmission(sm, leases, ask, place, m.ceiling()*100, m.now())}
	}
	busy.Ask, busy.Floor, busy.OtherBelowFloor, busy.inVM = ask, seen.d.Floor, seen.d.OtherBelowFloor, place == sched.InVM
	busy.otherMem = seen.d.Kind == sched.KindOtherMem
	busy.OtherHost, busy.OtherVM = sched.Other(seen.sm, seen.leases)
}

// capFloor caps a waiter's floor from the monitor's last cached sample, as `idem load` caps it (cappedFloor). It
// never takes a new sample; before the first, the floor is left as it is.
func (m *Monitor) capFloor(place sched.Place, floor float64) float64 {
	m.mu.Lock()
	sm, have := m.last, m.haveLast
	m.mu.Unlock()
	if !have {
		return floor
	}
	return cappedFloor(sched.Waiter{Place: place, Floor: floor}, sm, m.ceiling()*100)
}

func gibs(b int64) float64 { return float64(b) / (1 << 30) }

// freeNote is what a queued job adds to "queued behind ...": the CPU free under the ceiling now and what the job
// needs. It reads the monitor's last cached sample and never takes a new one. Empty for any other reason, or
// before the first sample.
func (m *Monitor) freeNote(why string, place sched.Place, ask sched.Pool) string {
	if !strings.HasPrefix(why, sched.QueuedPrefix) {
		return ""
	}
	m.mu.Lock()
	sm, have := m.last, m.haveLast
	m.mu.Unlock()
	if !have || sm.HostCap.CPU <= 0 {
		return ""
	}
	free := sched.FreeCPU(sm, m.Store.Leases(), place, m.ceiling()*100, m.now())
	free = math.Floor(free*10+1e-6) / 10
	if place == sched.OnHost {
		return fmt.Sprintf("; %.1f cores free, needs %.1f", free, ask.CPU)
	}
	limit := sm.HostCap.CPU
	if sm.VMCap.CPU > 0 {
		limit = math.Min(limit, sm.VMCap.CPU)
	}
	return fmt.Sprintf("; %.1f cores free, needs at least %s", free, sched.ShowFloor(sched.Floor(ask.CPU, limit*m.ceiling()), 0))
}

// BoundLockWait limits how long a job may wait for an exclusive lock: the queue limit, in enforce. In observe too
// when unclocked: no clock counts the wait, as for a post-deploy target, whose own clock leaves lock waits out
// (design §4.9). An ordinary observe run's clock, from Open, counts the wait and bounds it. off leaves it unbounded,
// as before.
func (m *Monitor) BoundLockWait(ctx context.Context, unclocked bool) (context.Context, context.CancelFunc) {
	if !m.boundsLockWait(unclocked) {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, m.queueLimit())
}

// LockWaitErr turns a lock wait that ran out of its bound (not the run being cancelled) into the same *BusyError
// a queue timeout gives, so the run is refused with exit 3. Any other error comes back unchanged. unclocked is as
// for BoundLockWait.
func (m *Monitor) LockWaitErr(ctx, bound context.Context, err error, started time.Time, why string, unclocked bool) error {
	if m.boundsLockWait(unclocked) {
		return m.busyOrErr(ctx, bound, err, started, why)
	}
	return err
}

func (m *Monitor) boundsLockWait(unclocked bool) bool {
	return m.Enforcing() || (unclocked && m.Enabled())
}

// busyOrErr turns "the queue limit ran out" into a BusyError and leaves every other error alone (a cancelled run
// is the caller's cancellation, not a busy machine).
func (m *Monitor) busyOrErr(ctx, qctx context.Context, err error, started time.Time, why string) error {
	if ctx.Err() == nil && errors.Is(qctx.Err(), context.DeadlineExceeded) {
		return m.newBusy(m.now().Sub(started), why)
	}
	return err
}

func (m *Monitor) newBusy(waited time.Duration, why string) *BusyError {
	e := &BusyError{Waited: waited, Why: why}
	now := m.now()
	hist, _ := metrics.Read(m.MetricsDir, now.Add(-metrics.Retention))
	for _, l := range m.Store.Leases() {
		age := now.Sub(l.Admitted)
		e.Holders = append(e.Holders, BusyHolder{Repo: l.Repo, Sha: l.Sha, Job: l.Job, Age: age})
		var durs []time.Duration
		for _, h := range hist {
			if h.Kind == metrics.KindJob && h.Repo == l.Repo && h.Job == l.Job && h.Outcome == sched.OutcomePass {
				durs = append(durs, time.Duration(h.DurMs)*time.Millisecond)
			}
		}
		if len(durs) == 0 {
			continue
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		if left := durs[(len(durs)-1)/2] - age; left > 0 && (e.Estimate == 0 || left < e.Estimate) {
			e.Estimate = left
		}
	}
	sort.SliceStable(e.Holders, func(i, j int) bool { return e.Holders[i].Age > e.Holders[j].Age })
	return e
}

// Boost raises a job's memory ask by factor for its next Enter: the retry after a memory kill (design §4.8.6).
func (m *Monitor) Boost(job string, factor float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.boost == nil {
		m.boost = map[string]float64{}
	}
	if m.boost[job] == 0 {
		m.boost[job] = 1
	}
	m.boost[job] *= factor
}

// Limits are the container limits for a job: cpus from its grant and memory at 125% of the memory ask, each
// clamped to what the Docker VM has. Zero (no limit) unless enforcing, and for a guessed weight.
func (m *Monitor) Limits(job string) (cpus float64, mem int64) {
	if !m.Enforcing() {
		return 0, 0
	}
	m.mu.Lock()
	s := m.slots[job]
	m.mu.Unlock()
	if s == nil || s.guessed {
		return 0, 0
	}
	cpus, mem = s.grant.CPU, s.ask.Mem+s.ask.Mem/4
	if c := s.vmCap.CPU; c > 0 && cpus > c {
		cpus = c
	}
	if c := s.vmCap.Mem; c > 0 && mem > c {
		mem = c
	}
	if mem < minContainerMem {
		mem = minContainerMem // docker refuses less than 6 MiB
	}
	return cpus, mem
}

const minContainerMem = 6 << 20

// Grant is what a job was admitted for (zero when it has no slot). In observe it is the ask: nothing is reduced.
func (m *Monitor) Grant(job string) sched.Pool {
	if m == nil {
		return sched.Pool{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.slots[job]; s != nil {
		return s.grant
	}
	return sched.Pool{}
}

// IsRefusal reports whether err ends a run for the machine's sake (busy past limits.queue, or a repeated memory
// kill): the run is refused with exit 3, never counted as a failed gate and never a pass.
func IsRefusal(err error) bool {
	var b *BusyError
	var r *ResourceError
	return errors.As(err, &b) || errors.As(err, &r)
}
