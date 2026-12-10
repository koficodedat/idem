package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
	"github.com/koficodedat/idem/internal/hub/store"
)

// ErrUnknownRun is returned for a run id the engine does not have.
var ErrUnknownRun = errors.New("unknown run")

// ErrInvalid is returned by Submit for a submission that cannot be a run.
var ErrInvalid = errors.New("invalid submission")

// Options are the parts an Engine is built from.
type Options struct {
	Store    Store
	Worker   Worker
	Poster   Poster
	Clock    Clock           // default: the system clock
	Settings policy.Settings // zero value: cap 6, supersede running runs
	Spawn    func(func())    // starts a worker task; default `go f()`. Tests queue the task and run it on demand.
	OnError  func(error)     // background failures and quarantined files; default: ignored

	// History reads the metrics log for the expected wait (plan 4.7); the engine asks at most once a minute. Nil, or
	// a History with too few passed runs, gives "wait unknown". Only used with Settings.Fair.
	History func() policy.History
	// OnEnded is called once for each run whose outcome was just decided, with the lock held: it must be quick and
	// must not call the engine. The daemon writes the run's line in the metrics log from it.
	OnEnded func(api.Run)
	// PageURL is the run page's link for a run, put on every status as its target_url. Nil: the page is off and no
	// status links to it.
	PageURL func(runID string) string

	// Health is read by CheckHealth and WatchHealth; when Docker does not answer or the disk is low the engine starts no
	// runs (health.go). Nil: the engine never pauses and starts runs as soon as policy says. MinFree is the free space
	// under which it pauses (default DefaultMinFree). HealthEvery is how often WatchHealth reads (default
	// DefaultHealthEvery).
	Health      HealthSource
	MinFree     uint64
	HealthEvery time.Duration
	// HealthTimeout is how long one reading may take before the engine calls the health unknown (default
	// DefaultHealthTimeout).
	HealthTimeout time.Duration
	// OnPause is called when the pause begins, changes its cause or ends (nil then), with the lock held: it must be quick
	// and must not call the engine. The daemon writes the log line from it.
	OnPause func(*api.Pause)
}

// Engine owns the runs. All changes go through one lock, each is written to disk before it counts, and policy
// decides every state change. Start must be called before anything else.
type Engine struct {
	o      Options
	outbox *Outbox

	mu      sync.Mutex
	runs    map[string]api.Run
	cancels map[string]context.CancelFunc // per active run; cancelling stops its worker
	live    map[string]bool               // runs whose worker has not returned yet
	held    map[string]*heldVerdict       // verdicts that could not be saved yet
	gen     map[string]uint64             // per run: how many workers were started; ties a verdict to its worker
	wake    chan struct{}                 // wakes Serve when a held verdict is due sooner than it planned for
	root    context.Context

	gate   gateState         // who holds the heavy lane and who waits for it (Settings.Fair)
	leases leaseBook         // host commands that hold a lease (lease.go)
	hist   policy.History    // the metrics log as the expected wait reads it
	histAt time.Time         // when hist was read; zero before the first read
	told   map[toldKey]*told // what each run's status lines have been told (progress.go); nil until first used
	pause  *pauseMachine     // nil without Options.Health (health.go)
}

// New builds an engine. It does not touch the disk until Start.
func New(o Options) *Engine {
	if o.Clock == nil {
		o.Clock = Real{}
	}
	if o.Spawn == nil {
		o.Spawn = func(f func()) { go f() }
	}
	if o.OnError == nil {
		o.OnError = func(error) {}
	}
	e := &Engine{
		o: o, runs: map[string]api.Run{}, cancels: map[string]context.CancelFunc{}, root: context.Background(),
		live: map[string]bool{}, held: map[string]*heldVerdict{}, gen: map[string]uint64{},
		wake: make(chan struct{}, 1), outbox: NewOutbox(o.Store, o.Poster, o.Clock),
	}
	e.outbox.OnDelivered = e.delivered
	e.leases = leaseBook{seen: map[string]*api.LeaseSeen{}, last: map[string]time.Time{}, since: o.Clock.Now()}
	if o.Health != nil {
		e.pause = &pauseMachine{}
	}
	return e
}

func (e *Engine) now() time.Time { return e.o.Clock.Now() }

func (e *Engine) report(err error) {
	if err != nil {
		e.o.OnError(err)
	}
}

// snapshot is every run, oldest first. The caller holds the lock.
func (e *Engine) snapshot() []api.Run {
	out := make([]api.Run, 0, len(e.runs))
	for _, r := range e.runs {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Submitted.Equal(out[j].Submitted) {
			return out[i].Submitted.Before(out[j].Submitted)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Runs returns a copy of every run, oldest first.
func (e *Engine) Runs() []api.Run {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshot()
}

// Get returns one run.
func (e *Engine) Get(id string) (api.Run, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.runs[id]
	return r, ok
}

// Events returns a run's event log.
func (e *Engine) Events(id string) ([]api.Event, error) { return e.o.Store.Events(id) }

// SubmitResult is what Submit returns. Duplicate is true when the sha already had a live run.
type SubmitResult struct {
	Run       api.Run
	Duplicate bool
}

// Submit accepts a run. It returns once the run's file is on disk; the caller may tell the user "accepted" then.
// The submission needs Repo.CommonDir, Sha, Tree and Ref; the engine sets the id, state and times. A sha that has a
// live run in the same repo returns that run.
func (e *Engine) Submit(in api.Run) (SubmitResult, error) {
	if in.Repo.CommonDir == "" || in.Sha == "" || in.Ref == "" {
		return SubmitResult{}, fmt.Errorf("%w: repo, sha and ref are required", ErrInvalid)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if dup, ok := policy.FindDuplicate(e.snapshot(), in.Repo.CommonDir, in.Sha); ok {
		return e.merge(dup, in)
	}
	run, err := e.create(in)
	if err != nil {
		return SubmitResult{}, err
	}
	e.runs[run.ID] = run
	e.note(run, "accepted")
	if err := e.handle(policy.Submitted{}); err != nil {
		return SubmitResult{Run: run}, err
	}
	if err := e.postQueued(e.runs[run.ID]); err != nil {
		return SubmitResult{Run: e.runs[run.ID]}, err
	}
	return SubmitResult{Run: e.runs[run.ID]}, nil
}

// merge folds a second submission of a live sha into its run (policy.Merge): more remotes, or the default branch. The
// run keeps its id and state. Posts for the new remotes are queued for the state the run is in, even when its outcome
// is already decided. The caller holds the lock.
func (e *Engine) merge(dup, in api.Run) (SubmitResult, error) {
	merged := policy.Merge(dup, in)
	if !reflect.DeepEqual(merged, dup) {
		if err := e.o.Store.Save(merged); err != nil {
			return SubmitResult{}, fmt.Errorf("save run %s: %w", merged.ID, err)
		}
		e.runs[merged.ID] = merged
		e.note(merged, "merged a second push of the sha")
		if err := e.handle(policy.Submitted{}); err != nil {
			return SubmitResult{Run: e.runs[merged.ID], Duplicate: true}, err
		}
		if err := e.repost(e.runs[merged.ID]); err != nil {
			return SubmitResult{Run: e.runs[merged.ID], Duplicate: true}, err
		}
	}
	return SubmitResult{Run: e.runs[merged.ID], Duplicate: true}, nil
}

// repost writes the status of the run's current state again. Same ids, so only posts that are missing are new.
func (e *Engine) repost(r api.Run) error {
	switch r.State {
	case api.StateQueued:
		return e.postQueued(r)
	case api.StateRunning:
		return e.post(r, api.PostRunning, "running")
	case api.StatePosting:
		return e.postFinal(r)
	}
	return nil
}

// create writes the new run file. Two runs of one sha in one second collide on the id; the next second is used.
func (e *Engine) create(in api.Run) (api.Run, error) {
	now := e.now()
	for i := 0; i < 20; i++ {
		id, err := store.NewRunID(now.Add(time.Duration(i)*time.Second), in.Sha)
		if err != nil {
			return api.Run{}, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		run := newRun(in, id, now)
		err = e.o.Store.Create(run)
		if errors.Is(err, store.ErrExists) {
			continue
		}
		if err != nil {
			return api.Run{}, fmt.Errorf("write run %s: %w", id, err)
		}
		return run, nil
	}
	return api.Run{}, errors.New("no free run id")
}

// newRun takes what the client may set and fills in what only the hub decides.
func newRun(in api.Run, id string, now time.Time) api.Run {
	r := in
	r.ID, r.Proto, r.State, r.Outcome, r.Submitted = id, api.Proto, api.StateQueued, api.OutcomeNone, now
	r.Attempt, r.Requeued, r.Restarts, r.AttachedTo, r.SupersededBy, r.Reason, r.Detail = 0, nil, 0, "", "", "", ""
	r.Started, r.Ended, r.LogDir = time.Time{}, time.Time{}, ""
	if r.Class == "" {
		r.Class = api.ClassNormal
	}
	if r.PinRef == "" {
		r.PinRef = "refs/idem/hub/" + id
	}
	if r.Source.Kind == "" {
		r.Source = api.Source{Kind: api.SourceLocalRepo, Path: r.Repo.CommonDir, Sha: r.Sha}
	}
	return r
}

// Cancel ends a run at the owner's request. Cancelling a run that already ended is not an error.
func (e *Engine) Cancel(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.runs[id]; !ok {
		return fmt.Errorf("%w: %s", ErrUnknownRun, id)
	}
	return e.handle(policy.Cancel{RunID: id})
}

// BranchDeleted drops the waiting runs of a branch that was deleted on this machine.
func (e *Engine) BranchDeleted(commonDir, ref string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.handle(policy.BranchDeleted{CommonDir: commonDir, Ref: ref})
}

// Pause stops the engine from starting any more runs. Runs that already hold a worker finish, and submissions are
// still accepted and kept on disk. The hub calls it when it drains before an exit; there is no way back, because the
// next hub starts fresh.
func (e *Engine) Pause() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.o.Settings.Paused = true
}

// Workers is the number of workers that have not returned yet. A run whose worker was told to stop still counts until
// the worker has cleaned up and returned.
func (e *Engine) Workers() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.live)
}

// Health counts runs by state and the posts still to deliver.
func (e *Engine) Health() api.Health {
	e.mu.Lock()
	h := api.Health{Proto: api.Proto}
	for _, r := range e.runs {
		switch {
		case r.State == api.StateQueued:
			h.Queued++
		case r.State.Active():
			h.Active++
		case r.State == api.StatePosting:
			h.Posting++
		}
	}
	h.Pause = e.pause.info()
	h.HealthUnknown = e.healthUnknown()
	e.mu.Unlock()
	h.Outbox, _ = e.outbox.Backlog()
	return h
}

// handle asks policy what the event means and applies each decision. The caller holds the lock. When a write fails
// the loop stops: what is in memory still matches what is on disk, and the next event recomputes the rest.
func (e *Engine) handle(ev policy.Event) error {
	set := e.o.Settings
	set.Live = e.live // workers that have not returned still hold their slots
	set.Paused = e.dispatchBlocked()
	for _, d := range policy.Step(e.snapshot(), ev, set, e.now()) {
		if err := e.apply(d); err != nil {
			return err
		}
	}
	return e.refreshLine("") // places and waits may have changed
}
