package cli

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/git"
)

// hubConfigKey is the local git setting that opts a repo in to the hub (plan 12.1). It is set in the common config, so
// every worktree of the repo is covered, and it is never committed.
const hubConfigKey = "idem.hub"

func hubAddCmd() *cobra.Command {
	var repo string
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Send this repo's pushes to the hub (sets git config idem.hub true)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, file, err := openHubRepo(repo)
			if err != nil {
				return err
			}
			if _, err := r.Run("config", "--file", file, hubConfigKey, "true"); err != nil {
				return &ExitError{Code: ExitFailed, Err: err}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "registered %s: its pushes now go to the hub (`idem hub status` shows whether it runs).\nUndo: idem hub remove\n", r.CommonDir)
			return nil
		},
	}
	cmd.Flags().StringVar(&repo, "repo", ".", "a checkout of the repo")
	return cmd
}

func hubRemoveCmd() *cobra.Command {
	var repo string
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Take this repo back to the synchronous gate (unsets git config idem.hub)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, file, err := openHubRepo(repo)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if _, err := r.Run("config", "--file", file, "--get", hubConfigKey); err != nil {
				fmt.Fprintf(out, "%s was not registered with the hub\n", r.CommonDir)
				return nil
			}
			if _, err := r.Run("config", "--file", file, "--unset", hubConfigKey); err != nil {
				return &ExitError{Code: ExitFailed, Err: err}
			}
			fmt.Fprintf(out, "unregistered %s: its pushes run the gate in the hook again\n", r.CommonDir)
			return nil
		},
	}
	cmd.Flags().StringVar(&repo, "repo", ".", "a checkout of the repo")
	return cmd
}

// openHubRepo finds the repo and the common config file the setting lives in.
func openHubRepo(path string) (*git.Repo, string, error) {
	r, err := git.Open(path)
	if err != nil {
		return nil, "", &ExitError{Code: ExitUsage, Err: fmt.Errorf("%s is not a git checkout: %w", path, err)}
	}
	return r, filepath.Join(r.CommonDir, "config"), nil
}
