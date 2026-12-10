package cli

import (
	"context"
	"os"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/config"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/gh"
	"github.com/koficodedat/idem/internal/hub/server"
	"github.com/koficodedat/idem/internal/hub/worker"
	"github.com/koficodedat/idem/internal/verify"
)

// HubParts are the pieces of the hub that touch the outside world: the worker that runs a run, the poster that sends
// statuses to GitHub, the deep checks of a submission and the hub's self-checks. `idem hub run` builds them with
// newHubParts and hands them to the daemon.
type HubParts struct {
	Worker    core.Worker
	Poster    core.Poster
	Validator server.Validator   // nil: no deep checks yet
	Checks    func() []api.Check // nil: no extra checks

	// Recover clears what a dead hub left behind; the daemon calls it once at start, before it dispatches.
	Recover func(ctx context.Context) (int, error)
	// SelfCheck is the worker's check of the environment, with the git dirs of the repositories the hub serves.
	SelfCheck func(ctx context.Context, gitDirs []string) []api.Check
	// Health builds the engine's health source: a cheap Docker call and the free space of the state and git volumes. The
	// engine pauses on it (design 4.10).
	Health func(gitDirs func() []string) core.HealthSource
	// Close releases the parts when the hub stops.
	Close func()
	// WorkState is the state directory the worker's runs use: the one a shell's sync runs use, so that locks, leases
	// and the machine queue are shared with them. (The hub's own state directory is another one.)
	WorkState string
}

// newHubParts builds the parts for one hub run. cfg is the parsed hub.yml; hubState is the hub's own state directory
// (its runs and outbox), which is not the directory the worker's runs use.
//
// The worker runs on app.StateDir(): $XDG_STATE_HOME/idem, else ~/.local/state/idem, the directory `idem` in a shell
// uses, so a hub run and a push in a terminal queue for the same machine and take the same exclusive locks. A hub
// under launchd has no XDG_STATE_HOME, so a shell that sets it uses another directory than the hub does; the hub's
// plist must carry the variable the shell has, or neither sets it.
//
// The poster knows each run's repository from its outbox entry (the git common dir the run was submitted with), where
// it takes the commit's posting lock and keeps the posted marker.
//
// hub.yml's pr-comment turns on the poster's comment on the pull request of a failed commit.
//
// The hook PR adds the Validator.
var newHubParts = func(cfg config.Config, _ string) (HubParts, error) {
	state := app.StateDir()
	w := worker.New(worker.Options{StateDir: state})
	p := gh.New(gh.Options{StateDir: state, Trusted: verify.ParseTrusted(os.Getenv("IDEM_TRUSTED")), PRComment: cfg.PRComment})
	return HubParts{
		Worker: w, Poster: p, Recover: w.Recover, WorkState: state, Close: p.Close,
		SelfCheck: func(ctx context.Context, gitDirs []string) []api.Check {
			return worker.SelfCheck(ctx, worker.SelfCheckOptions{StateDir: state, GitDirs: gitDirs, MinFree: cfg.MinFree()})
		},
		Health: func(gitDirs func() []string) core.HealthSource {
			return worker.Probe(worker.ProbeOptions{StateDir: state, GitDirs: gitDirs})
		},
	}, nil
}
