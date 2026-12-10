package core

import (
	"context"
	"fmt"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// The pause (design 4.10). The engine stops starting runs when Docker does not answer or the disk is nearly full, and
// starts them again by itself when both are well. A health source is asked now and then; the rules for what its answers
// mean are here, so tests drive them with a fake source and a fake clock.
//
//   - Docker: two failed readings in a row pause the hub. One is a blip. A run that ends not tested because Docker could
//     not start or lost its container counts as proof at once, so the run that is requeued for it does not start again
//     into the same outage and use up its one retry.
//   - Disk: the least free space over the state and git volumes under MinFree pauses the hub at once.
//   - Resume: two healthy readings in a row. A disk resumes only at 25% over MinFree, so a volume that hovers around
//     the limit does not make the hub flap.
//   - A hub that has not read yet holds its queue. After a restart in the middle of an outage the queue must not run
//     into a dead Docker before the first check. The first healthy reading releases it.
//
// Runs that already work are not stopped. Submissions are accepted and kept on disk as always.

// Defaults of the pause.
const (
	// DefaultMinFree is the free space under which the hub stops starting runs (hub.yml min-free-gib, 2 GiB).
	DefaultMinFree uint64 = 2 << 30
	// DefaultHealthEvery is how often WatchHealth reads the source.
	DefaultHealthEvery = 10 * time.Second

	dockerFailures = 2 // failed readings in a row that mean Docker is down
	resumeAfter    = 2 // healthy readings in a row that end a pause
)

// Vitals is one reading of the machine.
type Vitals struct {
	DockerOK  bool   // a cheap call (docker version) was answered within its bound
	DockerErr string // why not, for the log
	// FreeBytes is the least free space over the state and git volumes. FreeKnown is false when no volume could be read:
	// then the disk is not a reason to stop.
	FreeBytes uint64
	FreeKnown bool
}

// HealthSource is what the engine reads. Read must be bounded: it is called from one loop, and a source that hangs
// holds the queue as it was.
type HealthSource interface {
	Read(ctx context.Context) Vitals
}

// HealthFunc makes a HealthSource of a function.
type HealthFunc func(ctx context.Context) Vitals

// Read implements HealthSource.
func (f HealthFunc) Read(ctx context.Context) Vitals { return f(ctx) }

// pauseMachine is the state of the pause. A nil one never blocks: the engine has no health source.
type pauseMachine struct {
	read  bool // a reading has ended the start-up hold
	fails int  // Docker readings that failed in a row
	good  int  // healthy readings in a row while paused

	cause     api.PauseCause // empty while the hub dispatches
	announced api.PauseCause // the cause OnPause last heard of
	text      string
	since     time.Time
	changedAt time.Time // the last time the cause changed or went, for the status refresh that follows
}

// blocks says whether dispatch must wait: the hub has not read yet, or it is paused.
func (m *pauseMachine) blocks() bool { return m != nil && (!m.read || m.cause != "") }

// why is the words of the cause, or empty when the hub is not paused.
func (m *pauseMachine) why() string {
	if m == nil {
		return ""
	}
	return m.text
}

// info is the pause as the API shows it, or nil. A hub that has not read yet is not shown as paused: it has no cause.
func (m *pauseMachine) info() *api.Pause {
	if m == nil || m.cause == "" {
		return nil
	}
	return &api.Pause{Cause: m.cause, Text: m.text, Since: m.since}
}

// resumeLevel is the free space a paused disk must reach: a quarter over the limit.
func resumeLevel(minFree uint64) uint64 { return minFree + minFree/4 }

// diagnose says what is wrong with one reading, or "" when nothing is. While paused for Docker one failed reading is
// still a failure; while paused for the disk the higher resume level applies.
func (m *pauseMachine) diagnose(v Vitals, minFree uint64) api.PauseCause {
	if !v.DockerOK && (m.fails >= dockerFailures || m.cause == api.PauseDocker) {
		return api.PauseDocker
	}
	limit := minFree
	if m.cause == api.PauseDisk {
		limit = resumeLevel(minFree)
	}
	if v.FreeKnown && v.FreeBytes < limit {
		return api.PauseDisk
	}
	return ""
}

// observe takes one reading and reports whether the state of the pause changed: it began, ended, changed its cause, or
// the start-up hold ended.
func (m *pauseMachine) observe(v Vitals, minFree uint64, now time.Time) bool {
	if v.DockerOK {
		m.fails = 0
	} else {
		m.fails++
	}
	want := m.diagnose(v, minFree)
	switch {
	case m.cause == "" && want != "":
		m.begin(want, v, now)
		return true
	case m.cause == "":
		if !m.read && v.DockerOK {
			m.read = true // the first healthy reading releases the hold
			return true
		}
		return false
	case want == "" && v.DockerOK:
		if m.good++; m.good >= resumeAfter {
			m.end(now)
			return true
		}
		return false
	case want == "": // Docker failed once while the disk was the cause: not a healthy reading
		m.good = 0
		return false
	}
	m.good = 0
	if want != m.cause {
		m.begin(want, v, now)
		return true
	}
	return false
}

// proof takes a verdict that says Docker is gone as two failed readings. It reports whether the state changed.
func (m *pauseMachine) proof(now time.Time) bool {
	m.fails = max(m.fails, dockerFailures)
	m.good = 0
	if m.cause == api.PauseDocker {
		return false
	}
	m.begin(api.PauseDocker, Vitals{}, now)
	return true
}

func (m *pauseMachine) begin(cause api.PauseCause, v Vitals, now time.Time) {
	m.read, m.good = true, 0
	m.cause, m.since, m.changedAt = cause, now, now
	m.text = "Docker is not answering"
	if cause == api.PauseDisk {
		m.text = fmt.Sprintf("low disk (%.1f GiB free)", float64(v.FreeBytes)/(1<<30))
	}
}

func (m *pauseMachine) end(now time.Time) {
	m.cause, m.text, m.good, m.changedAt = "", "", 0, now
}

// settling says whether the last change is still young enough that a status held back by the limits of progress.go may
// be waiting to go out.
func (m *pauseMachine) settling(now time.Time, every time.Duration) bool {
	return m != nil && !m.changedAt.IsZero() && now.Sub(m.changedAt) < MinQueuedGap+2*every
}

func (e *Engine) minFree() uint64 {
	if e.o.MinFree > 0 {
		return e.o.MinFree
	}
	return DefaultMinFree
}

func (e *Engine) healthEvery() time.Duration {
	if e.o.HealthEvery > 0 {
		return e.o.HealthEvery
	}
	return DefaultHealthEvery
}

// dispatchBlocked is what policy is told: a drain, or the pause. The caller holds the lock.
func (e *Engine) dispatchBlocked() bool { return e.o.Settings.Paused || e.pause.blocks() }

// pauseText is the reason queued runs show, or empty. The caller holds the lock.
func (e *Engine) pauseText() string { return e.pause.why() }

// Paused says why the hub starts no runs, or nil when it does.
func (e *Engine) Paused() *api.Pause {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pause.info()
}

// CheckHealth reads the health source once and acts on what it says. Without a source it does nothing. The read is not
// done under the engine's lock.
func (e *Engine) CheckHealth(ctx context.Context) {
	if e.pause == nil {
		return
	}
	v := e.o.Health.Read(ctx)
	e.mu.Lock()
	defer e.mu.Unlock()
	if ctx.Err() != nil {
		return // cut short: the reading says nothing
	}
	e.paused(e.pause.observe(v, e.minFree(), e.now()))
}

// provenDockerDown is called with a verdict that says Docker could not run the job. The caller holds the lock.
func (e *Engine) provenDockerDown(v api.Verdict) {
	if e.pause == nil || v.Kind != api.VerdictNotTested || (v.Reason != api.ReasonDocker && v.Reason != api.ReasonDockerDown) {
		return
	}
	e.paused(e.pause.proof(e.now()))
}

// paused acts on a reading. A change is told to the owner and lets policy look at the queue again: a pause stops what
// it started, an end starts what waited. Without a change, a status that the limits of progress.go held back goes out
// as soon as they allow. The caller holds the lock.
func (e *Engine) paused(changed bool) {
	switch {
	case changed:
		if e.o.OnPause != nil && e.pause.cause != e.pause.announced { // the end of the start-up hold is not news
			e.pause.announced = e.pause.cause
			e.o.OnPause(e.pause.info())
		}
		e.report(e.handle(policy.Tick{}))
	case e.pause.settling(e.now(), e.healthEvery()):
		e.report(e.refreshLine(""))
	}
}

// WatchHealth reads the health source now and then, every HealthEvery, until ctx ends. Without a source it returns at
// once.
func (e *Engine) WatchHealth(ctx context.Context) {
	if e.pause == nil {
		return
	}
	for {
		e.CheckHealth(ctx)
		select {
		case <-ctx.Done():
			return
		case <-e.o.Clock.After(e.healthEvery()):
		}
	}
}
