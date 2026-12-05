package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/app"
)

func newPostDeploy() *cobra.Command {
	var url string
	var parallel int
	c := &cobra.Command{
		Use:   "post-deploy [target]",
		Short: "Check a deployed copy of HEAD with a post-deploy target, or list the targets",
		Long: "Runs a post-deploy target from .idem.yml on HEAD: it waits for the deploy, checks the hosted site is\n" +
			"this commit's, runs the target's jobs against it and posts the idem/<target> status. With no target it\n" +
			"lists them. --url replaces the target's url (http allowed), still checks the guards and posts nothing.\n" +
			"Exit 0 passed, 1 failed, 2 not tested or refused by a guard, 3 machine busy.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			defer a.View.Close()
			if len(args) == 0 {
				sha, err := a.Repo.Head()
				if err != nil {
					return &ExitError{Code: ExitUsage, Err: err}
				}
				names, err := a.PostDeployTargets(sha)
				if err != nil {
					return &ExitError{Code: ExitUsage, Err: err}
				}
				if len(names) == 0 {
					a.View.Note("no post-deploy targets in .idem.yml")
				}
				for _, n := range names {
					fmt.Fprintln(cmd.OutOrStdout(), n)
				}
				return nil
			}
			ctx, stop := signalContext(cmd)
			defer stop()
			out, err := a.PostDeploy(ctx, app.PostDeployOptions{Target: args[0], URL: url, Parallel: parallel})
			if out == nil {
				return &ExitError{Code: ExitUsage, Err: err} // nothing was attempted
			}
			if err != nil {
				a.View.Note("idem: " + err.Error())
			}
			if code := exitCode(out.Outcome.Exit); code != ExitOK {
				return &ExitError{Code: code} // the attempt already said why
			}
			return nil
		},
	}
	c.Flags().StringVar(&url, "url", "", "test this URL instead of the target's (http allowed); posts nothing")
	c.Flags().IntVar(&parallel, "parallel", 2, "jobs to run at once within a wave")
	return c
}

// exitCode maps a post-deploy outcome's exit to the command's exit codes (design §4.9).
func exitCode(exit int) int {
	switch exit {
	case 0:
		return ExitOK
	case 1:
		return ExitFailed
	case 3:
		return ExitRefused
	}
	return ExitUsage
}
