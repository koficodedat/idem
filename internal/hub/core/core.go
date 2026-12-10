// Package core is the hub's engine (plan 2.2 and 4): it takes submissions, asks policy what to do, drives a Worker,
// keeps every state change on disk, and posts statuses through an outbox. It has no sockets, no launchd and no
// GitHub client: the daemon, the real worker and the real poster plug in through the interfaces below.
//
// Run life: queued -> preparing -> running -> posting -> done. A run reaches posting when its outcome is decided
// and its final status is in the outbox; it reaches done when GitHub accepted that status. Each run ends exactly
// once and has exactly one final post per GitHub remote. After a crash, Start reads the runs back and repairs
// whatever the crash cut short.
package core

import (
	"context"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// Clock is the engine's time. Tests use a fake one; Real is the system clock.
type Clock interface {
	Now() time.Time
	// After returns a channel that receives once, after d.
	After(d time.Duration) <-chan time.Time
}

// Real is the system clock.
type Real struct{}

func (Real) Now() time.Time                         { return time.Now() }
func (Real) After(d time.Duration) <-chan time.Time { return time.After(d) }

// View is how a Worker reports to the hub while it runs.
type View interface {
	// Started says preparing is over and jobs begin: the run moves from preparing to running.
	Started()
	// Progress adds a line to the run's event log (a job started, a job ended).
	Progress(text string)
}

// Gate is implemented by the View of an engine that owns the heavy order (policy: fair). A worker asks it for its turn
// on the heavy lane before it asks the machine's scheduler for a heavy job, and gives the turn back when the job is
// done, so the hub has at most one heavy ticket in the scheduler's store and decides which run holds it. The
// signature is internal/load's HeavyGate, so a View can be handed to the scheduler as it is. A View that is not a Gate
// (policy: fifo, test doubles) leaves every heavy job in the store's FIFO.
type Gate interface {
	// Turn blocks until it is the turn of the run's job. wait, when not nil, is told why it waits. It returns ctx's
	// error when the run is stopped while it waits.
	Turn(ctx context.Context, job string, wait func(string)) (release func(), err error)
}

// Staged is implemented by the View of an engine that posts progress (policy: fair). A worker tells it when a job
// starts: done jobs have ended, of total, and job is the one that began. The engine posts a pending status for it.
type Staged interface {
	Stage(done, total int, job string)
}

// Logged is implemented by every View the engine hands out. A worker tells it the directory its job logs go to, so the
// hub can keep it on the run: the run page and `idem watch` read the logs from there.
type Logged interface {
	LogDir(dir string)
}

// Worker runs one run and says how it went. It stops when ctx is cancelled (the run was superseded or cancelled; the
// engine ignores what a stopped worker returns). A worker facts-only interface for remote workers comes later.
type Worker interface {
	Run(ctx context.Context, run api.Run, view View) api.Verdict
}

// Poster delivers one status to GitHub. It returns the HTTP status of the answer, or an error when no answer came
// back. A status in 200..299 means delivered; anything else is retried later. The same entry may arrive twice after
// a crash, so a Poster must treat a repeat as harmless.
//
// The engine never posts a final error for a reuse-class run that was cancelled or superseded, but the real Poster
// must still apply the kept-success rule itself (plan 17.3): never post a pending or error status over the newest
// trusted success that names the same tree. It can see statuses the engine cannot, for example a pass posted by a
// synchronous run.
type Poster interface {
	Post(ctx context.Context, e api.OutboxEntry) (status int, err error)
}

// Store is the durable state. internal/hub/store implements it. Every call that writes is one crash point: when it
// returns nil the data is on disk.
type Store interface {
	CleanTemp() error       // removes what a crashed write left; Start calls it once, never while writers run
	Create(r api.Run) error // fails with store.ErrExists when the id is taken
	Save(r api.Run) error
	LoadRuns() (runs []api.Run, quarantined []string, err error)
	AppendEvent(ev api.Event) error
	Events(runID string) ([]api.Event, error)
	PutOutbox(e api.OutboxEntry) error
	GetOutbox(id string) (api.OutboxEntry, bool, error)
	ListOutbox() ([]api.OutboxEntry, error)
	DeleteOutbox(id string) error
}
