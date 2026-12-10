package cli

import (
	"errors"
	"fmt"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/accept"
	"github.com/koficodedat/idem/internal/hub/config"
	"github.com/koficodedat/idem/internal/hub/daemon"
	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/hub/selfupdate"
	"github.com/koficodedat/idem/internal/hub/service"
	"github.com/koficodedat/idem/internal/hub/store"
	"github.com/koficodedat/idem/internal/version"
)

func hubRunCmd(env hubEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the hub in the foreground (the launchd agent runs this)",
		Long: "Runs the hub until it gets SIGTERM or SIGINT. It then finishes the runs that are working, starts no more, and exits 0.\n" +
			"It also exits 0 (to be restarted) when its own binary is replaced. A second hub exits 0 with \"already running (pid N)\".",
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
				StateDir: dir, Config: cfg, Worker: parts.Worker, Poster: parts.Poster,
				Resolver: accept.Git{}, Validator: parts.Validator, Pins: accept.New(),
				Version: version.Version, Checks: parts.Checks, Log: cmd.ErrOrStderr(),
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
				fmt.Fprintf(cmd.OutOrStdout(), "idem hub: %v\n", held)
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
