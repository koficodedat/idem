package app

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sample"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

// SchedulerDir and MetricsDir are the machine scheduler's state (design §4.8.1, §4.8.9).
func (a *App) SchedulerDir() string { return filepath.Join(a.StateDir, "sched") }
func (a *App) MetricsDir() string   { return filepath.Join(a.StateDir, "metrics") }

// Monitor is this run's scheduler view, built from the user config. A broken user config means the defaults and
// a note, never a failed run. Mode off returns a monitor that does nothing.
func (a *App) Monitor(runID string) *load.Monitor {
	return NewMonitor(MonitorSpec{StateDir: a.StateDir, Repo: filepath.Base(a.Repo.Dir), RunID: runID, Version: a.Version,
		DockerBin: a.Docker.Bin, Alive: holderAlive(a.Docker), Now: a.Now, Note: a.View.Note, Sample: a.sample, ReapRun: ReapWith(a.Docker)})
}

// MonitorSpec is what NewMonitor needs; `idem lock` has no App, so the pieces are explicit.
type MonitorSpec struct {
	StateDir, Repo, RunID, Version, DockerBin string
	Alive                                     lock.Alive
	Now                                       func() time.Time
	Note                                      func(string)
	Sample                                    func(context.Context) (sched.Sample, error) // nil reads the machine
	// ReapRun stops and removes a gone holder's containers by its run id (ReapWith). Nil reaps nothing.
	ReapRun func(ctx context.Context, runID string)
}

// reapTimeout bounds a waiter's reap of a gone holder's containers, as the 10 s the Alive check gives Docker. The
// reap runs without the admit lock, but the waiter itself waits for it.
const reapTimeout = 10 * time.Second

// ReapWith is MonitorSpec.ReapRun over Docker: the gone run's containers whose holder pid is gone.
func ReapWith(d *docker.CLI) func(context.Context, string) {
	return func(ctx context.Context, runID string) {
		ctx, cancel := context.WithTimeout(ctx, reapTimeout)
		defer cancel()
		_, _ = d.ReapRun(ctx, runID, docker.PIDAlive)
	}
}

// RecoverState clears what an idem that died left behind, for a hub that starts (hub plan section 8): the run-scoped
// containers and volumes of this host whose idem.pid is gone (the reap every run does at its start), then the leases
// of holders that are gone, which the scheduler store drops when it reads them. It returns how many Docker objects
// it removed. A live idem's objects and leases, and install caches, are left alone. Exclusive locks need nothing: a
// lock whose holder is gone is stale by the lock rule when the next job asks for it.
func RecoverState(ctx context.Context, d *docker.CLI, stateDir string) (int, error) {
	n, err := d.Reap(ctx, docker.PIDAlive)
	st := sched.Store{Dir: filepath.Join(stateDir, "sched"), Alive: holderAlive(d)}
	st.Leases() // reads the leases and removes the stale ones
	return n, err
}

// sampleOptions is how the machine is read for a state directory; dockerBin overrides the docker program.
func sampleOptions(stateDir, dockerBin string) sample.Options {
	opts := sample.Options{StateFile: filepath.Join(stateDir, "sched", "samples.json")}
	if bin := dockerBin; bin != "" {
		opts.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "docker" {
				name = bin
			}
			return sample.ExecRun(ctx, name, args...)
		}
	}
	return opts
}

// NewSharedSampler is the one machine poll of a process that runs several runs at once (the hub): every run's monitor
// attaches to it (RunOptions.Shared), and Docker is asked once per interval whatever the number of runs.
func NewSharedSampler(stateDir, dockerBin string) *load.Shared {
	opts := sampleOptions(stateDir, dockerBin)
	return load.NewShared(
		func(ctx context.Context) (sched.Sample, error) { return sample.TakeWith(ctx, opts) },
		func(ctx context.Context) ([]sample.RunStat, error) { return opts.ContainerStats(ctx) })
}

// NewMonitor builds a monitor over the state directory's scheduler files and the user config.
func NewMonitor(sp MonitorSpec) *load.Monitor {
	uc, err := userconfig.LoadDefault()
	if err != nil {
		if sp.Note != nil {
			sp.Note(fmt.Sprintf("ignoring the idem user config: %v", err))
		}
		uc = userconfig.Defaults()
	}
	opts := sampleOptions(sp.StateDir, sp.DockerBin)
	take := func(ctx context.Context) (sched.Sample, error) { return sample.TakeWith(ctx, opts) }
	if sp.Sample != nil {
		take = sp.Sample
	}
	// The monitor's poller and the run's waiters share their readings: a waiter decides on the poller's newest one
	// while it is fresh, instead of sampling again (design §4.8.3).
	st := sched.Store{Dir: filepath.Join(sp.StateDir, "sched"), Alive: sp.Alive, Sample: take, Readings: &sched.Readings{}}
	if reap := sp.ReapRun; reap != nil {
		st.Reap = func(ctx context.Context, o sched.Orphan) { reap(ctx, o.Holder.RunID) }
	}
	return &load.Monitor{
		Mode:       uc.Scheduler,
		Store:      st,
		MetricsDir: filepath.Join(sp.StateDir, "metrics"),
		Repo:       sp.Repo,
		RunID:      sp.RunID,
		Idem:       sp.Version,
		Ceiling:    uc.Ceiling / 100,
		Queue:      uc.Queue,
		HeavyLane:  uc.HeavyLane,
		Take:       take,
		Stats:      func(ctx context.Context) ([]sample.RunStat, error) { return opts.ContainerStats(ctx) },
		Now:        sp.Now,
	}
}

// QueuedRuns are this repository's runs waiting for the machine, with their position in the whole queue
// (design §4.8.5). Empty in observe mode: nothing waits there.
func (a *App) QueuedRuns() []load.WaiterView {
	st := sched.Store{Dir: filepath.Join(a.StateDir, "sched"), Alive: holderAlive(a.Docker)}
	name := filepath.Base(a.Repo.Dir)
	var out []load.WaiterView
	all := st.Waiting()
	lanePos := load.LanePositions(all)
	for i, w := range all {
		if w.Repo == name {
			out = append(out, load.WaiterView{Position: i + 1, Lane: string(w.Lane), LanePosition: lanePos[i], Repo: w.Repo, Sha: w.Sha, Job: w.Job, Since: w.Since, Why: w.Why})
		}
	}
	return out
}
