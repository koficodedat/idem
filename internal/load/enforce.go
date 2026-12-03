package load

import (
	"context"
	"errors"
	"fmt"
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
}

func (e *BusyError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "machine busy: waited %s and the machine never had room", e.Waited.Round(time.Second))
	if e.Why != "" {
		fmt.Fprintf(&b, " (%s)", e.Why)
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
	b.WriteString(". Push again in a few minutes.")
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

// admit waits for room for a job, up to the queue limit. wait receives why the job is waiting.
func (m *Monitor) admit(ctx context.Context, job string, place sched.Place, weight sched.Pool, wait func(string)) (*sched.Handle, time.Duration, sched.Pool, error) {
	who := lock.Holder{PID: os.Getpid(), RunID: m.RunID, Repo: m.Repo, Sha: m.Sha, Job: job}
	started := m.now()
	qctx, cancel := context.WithTimeout(ctx, m.queueLimit())
	defer cancel()
	tk, err := m.Store.Ticket(qctx, who)
	if err != nil {
		return nil, 0, sched.Pool{}, m.busyOrErr(ctx, qctx, err, started, "")
	}
	var last string
	var vm sched.Pool
	decide := func(sm sched.Sample, leases []sched.Lease) (bool, string) {
		ok, why := sched.Decide(sm, leases, weight, place, m.ceiling()*100, m.now())
		if ok {
			vm = sm.VMCap
		}
		return ok, why
	}
	h, err := m.Store.AdmitAs(qctx, tk, place, weight, decide, func(why string) {
		last = why
		if wait != nil {
			wait(why)
		}
	})
	if err != nil {
		return nil, 0, sched.Pool{}, m.busyOrErr(ctx, qctx, err, started, last)
	}
	return h, m.now().Sub(started), vm, nil
}

// BoundLockWait limits how long a job may wait for an exclusive lock: the queue limit, in enforce. Observe and off
// leave it unbounded, as before.
func (m *Monitor) BoundLockWait(ctx context.Context) (context.Context, context.CancelFunc) {
	if !m.Enforcing() {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, m.queueLimit())
}

// LockWaitErr turns a lock wait that ran out of its bound (not the run being cancelled) into the same *BusyError
// a queue timeout gives, so the run is refused with exit 3. Any other error comes back unchanged.
func (m *Monitor) LockWaitErr(ctx, bound context.Context, err error, started time.Time, why string) error {
	if m.Enforcing() {
		return m.busyOrErr(ctx, bound, err, started, why)
	}
	return err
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

// Boost raises a job's weight by factor for its next Enter: the retry after a memory kill (design §4.8.6).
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

// Limits are the container limits for a job: cpus from its weight and memory at 125% of the memory weight, each
// clamped to what the Docker VM has. Zero (no limit) unless enforcing.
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
	cpus, mem = s.weight.CPU, s.weight.Mem+s.weight.Mem/4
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

// Weight is what a job was admitted for (zero when it has no slot).
func (m *Monitor) Weight(job string) sched.Pool {
	if m == nil {
		return sched.Pool{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.slots[job]; s != nil {
		return s.weight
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
