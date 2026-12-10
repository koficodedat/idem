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
//   - Docker: two failed readings in a row pause the hub. One is a blip. A run that ends not tested because Docker did not
//     answer at all counts as proof at once, so the run that is requeued for it does not start again into the same
//     outage and use up its one retry. A run that only could not start its container counts as one failed reading: while
//     the probe answers, one job's trouble is not the hub's.
//   - Disk: the least free space over the state and git volumes under MinFree pauses the hub at once.
//   - Resume: two healthy readings in a row. A disk resumes only at 25% over MinFree, so a volume that hovers around
//     the limit does not make the hub flap. That level holds for as long as the pause lasts, whatever its cause is
//     meanwhile.
//   - A hub that has not read yet holds its queue. After a restart in the middle of an outage the queue must not run
//     into a dead Docker before the first check. The first healthy reading releases it.
//   - A reading that does not come in time, or a volume that does not answer, is unknown, not healthy and not sick: the
//     state stays as it was and the hub says so (Health.HealthUnknown).
//
// Runs that already work are not stopped. Submissions are accepted and kept on disk as always.

// Defaults of the pause.
const (
	// DefaultMinFree is the free space under which the hub stops starting runs (hub.yml min-free-gib, 2 GiB).
	DefaultMinFree uint64 = 2 << 30
	// DefaultHealthEvery is how often WatchHealth reads the source.
	DefaultHealthEvery = 10 * time.Second
	// DefaultHealthTimeout is how long the engine waits for one reading before it calls the health unknown and goes on.
	// The probe bounds its own parts well under this; it is the last word for a source that hangs.
	DefaultHealthTimeout = 30 * time.Second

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
	// DiskHung says that a volume did not answer in time (a hung mount). The room of the others is in FreeBytes, but the
	// disk is not known to be well: a pause for the disk is kept, and nothing starts one.
	DiskHung bool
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
	told      api.PauseCause // the cause the queued runs' event logs last heard of
	text      string
	since     time.Time
	changedAt time.Time // the last time the cause changed or went, for the status refresh that follows

	diskLow bool   // the disk fell under the limit during this pause, so it ends only at the resume level
	low     uint64 // the last free space seen under the limit that applied, for the words of a disk pause
	unknown bool   // the last reading was cut short or did not cover every volume

	stuck bool // a reading that the engine gave up on has not returned yet (Engine.mu)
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
	if v.FreeKnown && v.FreeBytes < m.limit(minFree) {
		return api.PauseDisk
	}
	if v.DiskHung && m.diskLow {
		return api.PauseDisk // a volume that does not answer cannot show that the room is back
	}
	return ""
}

// limit is the free space the disk must have: MinFree, and the resume level once the disk fell under it during this
// pause, whatever the cause is now.
func (m *pauseMachine) limit(minFree uint64) uint64 {
	if m.diskLow {
		return resumeLevel(minFree)
	}
	return minFree
}

// observe takes one reading and reports whether the state of the pause changed: it began, ended, changed its cause, or
// the start-up hold ended.
func (m *pauseMachine) observe(v Vitals, minFree uint64, now time.Time) bool {
	if v.DockerOK {
		m.fails = 0
	} else {
		m.fails++
	}
	m.unknown = v.DiskHung
	if v.FreeKnown && v.FreeBytes < minFree {
		m.diskLow = true
	}
	if v.FreeKnown && v.FreeBytes < m.limit(minFree) {
		m.low = v.FreeBytes
	}
	want := m.diagnose(v, minFree)
	switch {
	case m.cause == "" && want != "":
		m.begin(want, now)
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
		m.begin(want, now)
		return true
	}
	return false
}

// proof takes a verdict that says Docker is gone as two failed readings, and one that says a job's container could not
// start as one. It reports whether the state changed.
func (m *pauseMachine) proof(reason string, now time.Time) bool {
	if reason != api.ReasonDockerDown {
		m.fails = max(m.fails, 1) // the next failed reading makes two; a good one clears it
		return false
	}
	m.fails = max(m.fails, dockerFailures)
	m.good = 0
	if m.cause == api.PauseDocker {
		return false
	}
	m.begin(api.PauseDocker, now)
	return true
}

func (m *pauseMachine) begin(cause api.PauseCause, now time.Time) {
	m.read, m.good = true, 0
	m.cause, m.since, m.changedAt = cause, now, now
	m.text = "Docker is not answering"
	if cause == api.PauseDisk {
		m.text = fmt.Sprintf("low disk (%.1f GiB free)", float64(m.low)/(1<<30))
	}
}

func (m *pauseMachine) end(now time.Time) {
	m.cause, m.text, m.good, m.changedAt, m.diskLow = "", "", 0, now, false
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
	v, ok := e.readHealth(ctx)
	e.mu.Lock()
	defer e.mu.Unlock()
	if ctx.Err() != nil {
		return // cut short: the reading says nothing
	}
	if !ok {
		e.pause.unknown = true // the state stays as it was
		return
	}
	e.paused(e.pause.observe(v, e.minFree(), e.now()))
}

// readHealth asks the source for one reading and waits for it at most HealthTimeout. A source that does not answer in
// time is left behind, its context cancelled, and is not asked again until it has returned: a hung statfs must not pile
// up one stuck call per reading. ok is false when there is no reading.
func (e *Engine) readHealth(ctx context.Context) (v Vitals, ok bool) {
	e.mu.Lock()
	stuck := e.pause.stuck
	e.mu.Unlock()
	if stuck {
		return Vitals{}, false
	}
	rctx, cancel := context.WithCancel(ctx)
	got := make(chan Vitals, 1)
	go func() { got <- e.o.Health.Read(rctx) }()
	select {
	case v := <-got:
		cancel()
		return v, true
	case <-ctx.Done():
		cancel()
		return Vitals{}, false
	case <-e.o.Clock.After(e.healthTimeout()):
		cancel()
		e.mu.Lock()
		e.pause.stuck = true
		e.mu.Unlock()
		go func() {
			<-got
			e.mu.Lock()
			e.pause.stuck = false
			e.mu.Unlock()
		}()
		return Vitals{}, false
	}
}

// healthUnknown says that the last reading did not cover everything: it did not come in time, or a volume did not
// answer. The caller holds the lock.
func (e *Engine) healthUnknown() bool {
	return e.pause != nil && e.pause.unknown
}

// HealthUnknown is healthUnknown for callers outside the engine.
func (e *Engine) HealthUnknown() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.healthUnknown()
}

func (e *Engine) healthTimeout() time.Duration {
	if e.o.HealthTimeout > 0 {
		return e.o.HealthTimeout
	}
	return DefaultHealthTimeout
}

// provenDockerDown is called with a verdict that says Docker could not run the job. The caller holds the lock.
func (e *Engine) provenDockerDown(v api.Verdict) {
	if e.pause == nil || v.Kind != api.VerdictNotTested || (v.Reason != api.ReasonDocker && v.Reason != api.ReasonDockerDown) {
		return
	}
	e.paused(e.pause.proof(v.Reason, e.now()))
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
		e.tellQueued()
		e.report(e.handle(policy.Tick{}))
	case e.pause.settling(e.now(), e.healthEvery()):
		e.report(e.refreshLine(""))
	}
}

// tellQueued puts what the pause is now in the event log of each queued run: a held push follows that log and would
// print nothing else for as long as an outage lasts. Only a change of the cause is told, not the end of the start-up
// hold. The caller holds the lock.
func (e *Engine) tellQueued() {
	if e.pause.cause == e.pause.told {
		return
	}
	e.pause.told = e.pause.cause
	text := "dispatch resumed"
	if why := e.pause.why(); why != "" {
		text = "dispatch paused: " + why + ". The run waits here and starts by itself when it clears"
	}
	for _, r := range e.runs {
		if r.State == api.StateQueued {
			e.event(api.Event{Time: e.now(), RunID: r.ID, Kind: api.EventNote, Text: text})
		}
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
