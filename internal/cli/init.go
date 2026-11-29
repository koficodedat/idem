package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/initcmd"
	"github.com/koficodedat/idem/internal/version"
)

func newInit() *cobra.Command {
	var force bool
	c := &cobra.Command{
		Use:   "init",
		Short: "Set this repo up for idem: .idem.yml, .idem/Dockerfile, the image workflow and the git hooks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			owner, name, ok := a.Repo.RemoteRepo("origin")
			if !ok {
				return &ExitError{Code: ExitUsage, Err: errors.New("origin is not a github.com repository: idem init names the image after it")}
			}
			d, err := initcmd.Detect(a.Repo.Dir, owner, name, a.DefaultBranch("origin"))
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			minIdem := strings.TrimSuffix(version.Version, "-dev")
			if minIdem == "0.0.0" {
				minIdem = "0.1.0"
			}
			actionSha := resolveActionSha(cmd)
			files, err := d.Files(minIdem, actionSha, strings.TrimSuffix(version.Version, "-dev"))
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			var paths []string
			for p := range files {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			// Every write goes through an os.Root scoped to the checkout: a symlink in the repo can't redirect
			// a write outside it.
			repoRoot, err := os.OpenRoot(a.Repo.Dir)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			defer repoRoot.Close()
			if !force {
				var exist []string
				for _, p := range paths {
					if _, err := repoRoot.Lstat(p); err == nil {
						exist = append(exist, p)
					}
				}
				if len(exist) > 0 {
					return &ExitError{Code: ExitUsage, Err: fmt.Errorf("%s already exist; run with --force to overwrite", strings.Join(exist, ", "))}
				}
			}
			w := cmd.OutOrStdout()
			for _, p := range paths {
				if err := repoRoot.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					return &ExitError{Code: ExitUsage, Err: err}
				}
				if err := repoRoot.WriteFile(p, files[p], 0o644); err != nil {
					return &ExitError{Code: ExitUsage, Err: fmt.Errorf("writing %s: %w", p, err)}
				}
				fmt.Fprintln(w, "wrote "+p)
			}
			hooks, err := a.InstallHooks(".githooks", force)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			for _, h := range hooks {
				fmt.Fprintln(w, "wrote "+h)
			}
			fmt.Fprintln(w, "core.hooksPath = .githooks")
			fmt.Fprintln(w)
			fmt.Fprint(w, d.Guidance(actionSha, strings.TrimSuffix(version.Version, "-dev")))
			return nil
		},
	}
	c.Flags().BoolVar(&force, "force", false, "overwrite files that already exist")
	return c
}

// resolveActionSha is the commit of this release's actions (setup, verify): the actions-v<version> tag, which
// the release process puts on the commit that pins this version's checksums (docs/releasing.md). A
// development build, or a lookup that fails, falls back to main with a warning: pin it before relying on it.
func resolveActionSha(cmd *cobra.Command) string {
	if version.ActionSha != "main" {
		return version.ActionSha
	}
	if !strings.HasSuffix(version.Version, "-dev") {
		ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
		defer cancel()
		if sha, err := github.TagCommit(ctx, "koficodedat", "idem", "actions-v"+version.Version); err == nil {
			return sha
		}
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "idem: warning: the workflows reference koficodedat/idem actions at main; pin them to a release commit")
	return "main"
}
