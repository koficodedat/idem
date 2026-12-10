// Package worker is the hub's real worker: it runs one run's gate with the same code a synchronous push uses
// (app.App.Run), and says how it went as a verdict the engine understands (hub plan 2.4, slice 1).
//
// Each run gets its own app.App, built from the repository the run names, with its own view and output. Nothing is
// shared between runs but the machine itself: Docker, the scheduler's files in the state directory and the exclusive
// locks. All runs carry the hub's pid in their Docker labels, leases and locks, which is what lets a restarted hub tell
// what its dead predecessor left behind (Recover).
//
// A run differs from a sync run in four ways, all set through app.RunOptions and never changing a sync run:
//   - no run clock (limits.run): nobody waits on the push;
//   - the scheduler queues even when the user's config says observe or off (off then acts as observe), and without a
//     queue limit; container limits still follow that config, so only enforce has any;
//   - a missing gate image is pulled, with a bound on the time it takes;
//   - the run's output is the job logs under the repository's idem directory, and its progress goes to the View.
package worker

import (
	"context"
	"io"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
)

// DefaultPullTimeout bounds one image pull.
const DefaultPullTimeout = 20 * time.Minute

// Options set up a Worker. The zero value is a worker for this machine's real state.
type Options struct {
	// StateDir holds the scheduler's files and the exclusive locks; default app.StateDir(). Tests and a dev hub point
	// it at a scratch directory.
	StateDir string
	// Docker is the client every run uses; default one for this machine (docker.HostID). Its Host labels what the
	// runs create and what Recover reaps.
	Docker *docker.CLI
	// PullTimeout bounds one image pull; default DefaultPullTimeout.
	PullTimeout time.Duration
	// Now is the clock for progress lines; default time.Now.
	Now func() time.Time
}

// Worker implements core.Worker. It holds no state of a run: it is safe to call Run from many goroutines.
type Worker struct{ o Options }

var _ core.Worker = (*Worker)(nil)

// New returns a worker.
func New(o Options) *Worker {
	if o.StateDir == "" {
		o.StateDir = app.StateDir()
	}
	if o.Docker == nil {
		o.Docker = &docker.CLI{Host: docker.HostID(o.StateDir)}
	}
	if o.PullTimeout <= 0 {
		o.PullTimeout = DefaultPullTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Worker{o}
}

// Run runs the gate for the run's pinned commit and returns the verdict. It stops when ctx ends: containers are
// killed and removed, and the locks and leases are released, by the same code that does so when a sync run is
// interrupted. What it returns after that is not tested; the engine ignores it.
func (w *Worker) Run(ctx context.Context, run api.Run, view core.View) api.Verdict {
	p := newProgress(view, w.o.Now)
	view.Progress("preparing")
	r, err := repoFor(run)
	if err != nil {
		return failedPrecondition("repo", err.Error())
	}
	a := app.ForRepo(r, io.Discard, p, w.o.StateDir)
	a.Docker = w.o.Docker
	if v := w.prepare(ctx, a, run.Sha, p); v != nil {
		return *v
	}
	c, err := a.Config(run.Sha)
	if err != nil {
		return fromError(err, false)
	}
	// TODO(hub): each run's monitor polls Docker on its own every 5 s, so six runs ask six times. That is accepted for
	// now. A poll shared between runs must keep each sample's START time as its age, and may only be combined with
	// the lease records read BEFORE that sample (sched.Reading.Before, measuredBefore): a cached sample combined with
	// newer lease records admits a job on memory that is already taken. Do it inside sched.Readings, not around Sample.
	opts := runOptions(run, p.planned(c), gateOf(view))
	opts.Logs = logsOf(view)
	out, err := a.Run(ctx, opts)
	return verdictOf(ctx, a.Store, run.Sha, out, err)
}

// gateOf is the view as the run's gate on the heavy lane, or nil when the hub does not own that order (policy: fifo).
func gateOf(v core.View) core.Gate {
	if g, ok := v.(core.Gate); ok {
		return g
	}
	return nil
}

// logsOf is how the run tells the view where its job logs go, or nil when the view keeps no such thing.
func logsOf(v core.View) func(string) {
	if l, ok := v.(core.Logged); ok {
		return l.LogDir
	}
	return nil
}

// runOptions is what makes a run of the hub differ from a sync run: no run clock, queueing for the machine even when
// the user's scheduler is observe, and no limit on that wait. Nobody waits on the push, and the queue is the hub's job.
// With a gate, a heavy job asks the hub for its turn before it takes a ticket in the scheduler's store.
func runOptions(run api.Run, planned func(reuse bool), gate core.Gate) app.RunOptions {
	o := app.RunOptions{Sha: run.Sha, Ranges: run.Ranges, RunLimit: -1, AdmitAlways: true, NoQueueLimit: true, Planned: planned}
	if gate != nil {
		o.HeavyGate = gate // not assigned when nil: a nil core.Gate in the interface would not be a nil gate
	}
	return o
}

// Recover clears what a hub that died left behind: its containers and volumes (labelled with its dead pid) and its
// leases. The daemon calls it once at start, before it dispatches anything. It returns how many Docker objects it
// removed. Runs that were active are moved back to queued by the engine, not here.
func (w *Worker) Recover(ctx context.Context) (int, error) {
	return app.RecoverState(ctx, w.o.Docker, w.o.StateDir)
}
