package app

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/koficodedat/idem/internal/load"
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
	uc, err := userconfig.LoadDefault()
	if err != nil {
		a.View.Note(fmt.Sprintf("ignoring the idem user config: %v", err))
		uc = userconfig.Defaults()
	}
	opts := sample.Options{StateFile: filepath.Join(a.SchedulerDir(), "samples.json")}
	if bin := a.Docker.Bin; bin != "" {
		opts.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "docker" {
				name = bin
			}
			return sample.ExecRun(ctx, name, args...)
		}
	}
	return &load.Monitor{
		Mode:       uc.Scheduler,
		Store:      sched.Store{Dir: a.SchedulerDir(), Alive: holderAlive(a.Docker), Sample: func(ctx context.Context) (sched.Sample, error) { return sample.TakeWith(ctx, opts) }},
		MetricsDir: a.MetricsDir(),
		Repo:       filepath.Base(a.Repo.Dir),
		RunID:      runID,
		Idem:       a.Version,
		Ceiling:    uc.Ceiling / 100,
		Take:       func(ctx context.Context) (sched.Sample, error) { return sample.TakeWith(ctx, opts) },
		Stats:      func(ctx context.Context) ([]sample.RunStat, error) { return opts.ContainerStats(ctx) },
		Now:        a.Now,
	}
}
