package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/connect"
	"github.com/koficodedat/idem/internal/hub/runview"
)

// exitInterrupted is the conventional code of a command ended by Ctrl-C.
const exitInterrupted = 130

func newWait() *cobra.Command {
	var timeout time.Duration
	c := &cobra.Command{
		Use:   "wait [commit|run-id]",
		Short: "Follow a run in the hub and exit with its verdict",
		Long: "Follows the newest hub run of a commit (HEAD by default) or a run id, printing its progress, and exits with the\n" +
			"verdict: 0 passed, 1 failed, 3 not tested or error, 4 cancelled or superseded, 124 when --timeout ended first (the\n" +
			"run goes on: run the command again). A finished run returns at once. There is no time limit unless --timeout is set;\n" +
			"an agent with a 10 minute tool call passes --timeout 9m.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}
			ctx, stop := signalContext(cmd)
			defer stop()
			c, err := connectHub(ctx)
			if err != nil {
				return err
			}
			run, err := pickRun(ctx, c, arg, nil)
			if err != nil {
				return err
			}
			return waitFor(ctx, cmd, c, run, timeout)
		},
	}
	c.Flags().DurationVar(&timeout, "timeout", 0, "stop waiting after this long and exit 124 (default: no limit)")
	return c
}

// waitFor follows run until its outcome, the timeout or an interrupt.
func waitFor(ctx context.Context, cmd *cobra.Command, c *client.Client, run api.Run, timeout time.Duration) error {
	out := cmd.OutOrStdout()
	if run.Outcome == api.OutcomeNone {
		wctx := ctx
		if timeout > 0 {
			var cancel context.CancelFunc
			wctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		f := &runview.Follower{Client: c, Emit: func(l string) { fmt.Fprintln(out, l) }, Reconnect: reconnectHub}
		done, err := f.Follow(wctx, run.ID)
		switch {
		case err == nil:
			run = done
		case ctx.Err() != nil:
			return &ExitError{Code: exitInterrupted}
		case errors.Is(err, context.DeadlineExceeded):
			return stillRunning(ctx, cmd, c, run.ID)
		default:
			return hubError(err)
		}
	}
	fmt.Fprintln(out, runview.Verdict(run))
	if code := runview.Exit(run.Outcome); code != runview.ExitPass {
		return &ExitError{Code: code}
	}
	return nil
}

// reconnectHub finds the hub again after a stream broke; a hub that restarted is up in seconds.
func reconnectHub(ctx context.Context) (*client.Client, error) {
	o, err := connect.EnsureOptions()
	if err != nil {
		return nil, err
	}
	c, _, err := client.Ensure(ctx, o)
	return c, err
}

// stillRunning is the end of a wait whose own timeout came first: it says where the run is and exits 124.
func stillRunning(ctx context.Context, cmd *cobra.Command, c *client.Client, id string) error {
	run, err := c.Get(ctx, id)
	if err != nil {
		return hubError(err)
	}
	if run.Outcome != api.OutcomeNone { // it ended in the moment between
		fmt.Fprintln(cmd.OutOrStdout(), runview.Verdict(run))
		return &ExitError{Code: runview.Exit(run.Outcome)}
	}
	fmt.Fprintln(cmd.OutOrStdout(), runview.StillRunning(run, positionOf(ctx, c, id)))
	return &ExitError{Code: runview.ExitTimeout}
}
