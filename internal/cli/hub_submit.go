package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/runview"
)

func newSubmit() *cobra.Command {
	var branch string
	c := &cobra.Command{
		Use:   "submit [commit]",
		Short: "Send a commit to the hub by hand (HEAD by default)",
		Long: "Does what a push does for the hub: queues the commit's gate and returns once the run is on disk. Use it to rerun a\n" +
			"commit that was pushed before the hub knew the repo, or after the hub's state was deleted. The branch is the one\n" +
			"whose tip is the commit; name it with --branch when none is.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			sha, err := resolveSha(a, args)
			if err != nil {
				return err
			}
			if branch == "" {
				if branch, err = branchAt(a, sha); err != nil {
					return err
				}
			}
			c, err := ensureHub(cmd.Context())
			if err != nil {
				return err
			}
			resp, err := c.Submit(cmd.Context(), a.HubRequest(statusRemote(a, sha), git.PushedRef{LocalSha: sha, RemoteRef: "refs/heads/" + branch}))
			if err != nil {
				return submitError(err)
			}
			fmt.Fprint(cmd.OutOrStdout(), runview.Block(resp, false))
			return nil
		},
	}
	c.Flags().StringVar(&branch, "branch", "", "the branch the commit belongs to (default: the branch whose tip it is)")
	return c
}

// branchAt is the branch whose tip is sha: the current branch when it is, else the first other one.
func branchAt(a *app.App, sha string) (string, error) {
	if cur, err := a.Repo.Run("symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		if tip, err := a.Repo.Run("rev-parse", "--verify", "--quiet", "refs/heads/"+cur); err == nil && tip == sha {
			return cur, nil
		}
	}
	out, err := a.Repo.Run("for-each-ref", "--points-at", sha, "--format=%(refname:short)", "refs/heads")
	if first, _, _ := strings.Cut(out, "\n"); err == nil && first != "" {
		return first, nil
	}
	return "", &ExitError{Code: ExitUsage, Err: fmt.Errorf("no branch has %s as its tip: name one with --branch", runview.Short(sha))}
}

// submitError words a hub refusal the way the hook does.
func submitError(err error) error {
	var se *client.StatusError
	if errors.As(err, &se) && se.Refused() {
		return &ExitError{Code: ExitUsage, Err: fmt.Errorf("%s (nothing was queued)", se.Error())}
	}
	return hubError(err)
}
