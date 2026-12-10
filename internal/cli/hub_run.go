package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/koficodedat/idem/internal/hub/accept"
	"github.com/koficodedat/idem/internal/hub/config"
	"github.com/koficodedat/idem/internal/hub/daemon"
	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/hub/selfupdate"
	"github.com/koficodedat/idem/internal/hub/service"
	"github.com/koficodedat/idem/internal/hub/store"
	"github.com/koficodedat/idem/internal/userconfig"
	"github.com/koficodedat/idem/internal/version"
)

// heldEvery is how often the "already running" line may reach a log.
const heldEvery = time.Minute

// announceHeld says whether to print "already running". A person at a terminal always sees it. When the output is a
// log file, the service manager is starting copies of the hub over and over while another one holds the lock, so the
// line is written at most once a minute; a stamp file in the state directory remembers when.
func announceHeld(out io.Writer, dir string, now time.Time) bool {
	if f, ok := out.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return true
	}
	stamp := filepath.Join(dir, "already-running.stamp")
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < heldEvery && !fi.ModTime().After(now) {
		return false
	}
	if err := os.WriteFile(stamp, nil, 0o600); err == nil {
		_ = os.Chtimes(stamp, now, now)
	}
	return true
}

// machineLane reads the machine's heavy lane from the user config, the file the scheduler's store reads: how many heavy
// jobs run at once. The scheduler mode is not read: the hub queues by the heavy lane and memory in every mode, because
// queueing is its job; `scheduler:` only decides container limits (design 4.10). A config that cannot be read gives the
// defaults, as it does for the worker's monitor, which says so in its own notes.
func machineLane() (width int) {
	uc, err := userconfig.LoadDefault()
	if err != nil {
		uc = userconfig.Defaults()
	}
	return uc.HeavyLane
}

func hubRunCmd(env hubEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the hub in the foreground (the launchd agent runs this)",
		Long: "Runs the hub until it gets SIGTERM or SIGINT. It then waits up to 15 s for the runs that are working, starts no more, and exits 0 (runs still working requeue).\n" +
			"It also exits 0 (to be restarted) when its own binary is replaced. A second hub exits 0 with \"already running (pid N)\"\n" +
			"(written to a log at most once a minute).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := paths.StateDir()
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			cfg, err := config.LoadDefault()
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err} // never run on defaults when the file could not be read
			}
			parts, err := newHubParts(cfg, dir)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			o := daemon.Options{
				StateDir: dir, Config: cfg, Worker: parts.Worker, Poster: parts.Poster, HeavyLane: machineLane(),
				MetricsDir: filepath.Join(parts.WorkState, "metrics"), // the log sync runs write, and `idem report` reads
				Resolver:   accept.Git{}, Validator: hubValidator(parts.Validator), Pins: accept.New(),
				Version: version.Version, Checks: parts.Checks, Log: cmd.ErrOrStderr(),
				Recover: parts.Recover, SelfCheck: parts.SelfCheck, Health: parts.Health, Close: parts.Close,
			}
			if exe, err := env.Exe(); err == nil {
				o.Binary = exe
				if stable, err := service.StableBinary(exe, env.Eval); err == nil {
					o.Binary = stable
				}
				o.BinaryStat = selfupdate.ExecStat(o.Binary)
			}
			code, err := daemon.Run(ctx, o)
			var held *store.HeldError
			if errors.As(err, &held) {
				if announceHeld(cmd.OutOrStdout(), dir, env.now()) {
					fmt.Fprintf(cmd.OutOrStdout(), "idem hub: %v\n", held)
				}
				return nil
			}
			if err != nil {
				return &ExitError{Code: ExitFailed, Err: err}
			}
			if code != 0 {
				return &ExitError{Code: code}
			}
			return nil
		},
	}
}
