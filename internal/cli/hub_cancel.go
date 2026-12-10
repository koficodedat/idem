package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/runview"
)

func hubCancelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <run-id|commit>",
		Short: "Cancel a run (the newest live run of a commit)",
		Long: "Stops a run and posts `error: cancelled by the owner` for its commit. A commit is resolved in this repo (or by\n" +
			"sha prefix across repos) to its newest run that has not ended.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connectHub(cmd.Context())
			if err != nil {
				return err
			}
			run, err := pickRun(cmd.Context(), c, args[0], func(r api.Run) bool { return r.Outcome == api.OutcomeNone })
			if err != nil {
				return err
			}
			got, err := c.Cancel(cmd.Context(), run.ID)
			if err != nil {
				return hubError(err)
			}
			if got.Outcome != api.OutcomeCancelled {
				return &ExitError{Code: ExitFailed, Err: fmt.Errorf("run %s had already ended: %s", got.ID, runview.Verdict(got))}
			}
			fmt.Fprintln(cmd.OutOrStdout(), runview.Verdict(got))
			return nil
		},
	}
}
