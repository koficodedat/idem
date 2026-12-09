package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/verify"
	"github.com/koficodedat/idem/internal/version"
)

func newVerify() *cobra.Command {
	return &cobra.Command{
		Use:   "verify",
		Short: "Check the idem status in GitHub Actions (the required ci job's last step)",
		Long: "Runs in GitHub Actions, in a checkout of the PR head (or the pushed commit on main). Inputs come from\n" +
			"the environment only: HEAD_SHA, EVENT_NAME, REPO (owner/name), IDEM_TRUSTED, IDEM_WAIT and GH_TOKEN.\n" +
			"Passes when the newest idem status is a success by a trusted login that names this commit's tree, a\n" +
			"platform .idem.yml pins and an idem version at or above its minimum. With no status yet it polls for\n" +
			"IDEM_WAIT. A pending status from a trusted login fails at once (idem has the commit and reruns this\n" +
			"check when it posts a pass); an error status fails with its reason.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			need := func(k string) (string, error) {
				v := strings.TrimSpace(os.Getenv(k))
				if v == "" {
					return "", fmt.Errorf("%s is not set", k)
				}
				return v, nil
			}
			var missing []error
			sha, err := need("HEAD_SHA")
			missing = append(missing, err)
			event, err := need("EVENT_NAME")
			missing = append(missing, err)
			repo, err := need("REPO")
			missing = append(missing, err)
			token, err := need("GH_TOKEN")
			missing = append(missing, err)
			if err := errors.Join(missing...); err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			owner, name, ok := strings.Cut(repo, "/")
			if !ok {
				return &ExitError{Code: ExitUsage, Err: fmt.Errorf("REPO %q is not owner/name", repo)}
			}
			wait := verify.DefaultWait
			if w := os.Getenv("IDEM_WAIT"); w != "" {
				d, err := config.ParseDuration(w)
				if err != nil {
					return &ExitError{Code: ExitUsage, Err: fmt.Errorf("IDEM_WAIT: %w", err)}
				}
				wait = d
			}
			c, err := app.LoadConfig(config.FileName, version.Version)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: fmt.Errorf("%w (verify runs in a checkout of the commit being verified)", err)}
			}
			api := &github.Client{Token: token}
			ctx := cmd.Context()
			ownerType := ""
			listed := verify.ParseTrusted(os.Getenv("IDEM_TRUSTED"))
			if len(listed) == 0 { // unset, or only commas and spaces: the owner fallback needs the owner type
				if ownerType, err = api.OwnerType(ctx, owner, name); err != nil {
					return &ExitError{Code: ExitFailed, Err: fmt.Errorf("reading the repo owner: %w", err)}
				}
			}
			trusted, err := verify.Trusted(listed, owner, ownerType)
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "::error::%v\n", err)
				return &ExitError{Code: ExitFailed}
			}
			v := verify.Run(ctx, api, verify.Params{
				Owner: owner, Repo: name, Sha: sha, IsMain: event == "push",
				Rules: verify.RulesFrom(c, trusted), Wait: wait, Out: cmd.OutOrStdout(),
			})
			if v.Kind == verify.Pass {
				fmt.Fprintln(cmd.OutOrStdout(), "✓ "+v.Message)
				return nil
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "::error::%s\n", v.Message)
			return &ExitError{Code: ExitFailed}
		},
	}
}
