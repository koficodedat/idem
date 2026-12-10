package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/initcmd"
	"github.com/koficodedat/idem/internal/version"
)

func newInit() *cobra.Command {
	var force bool
	var profileName string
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
			root := os.DirFS(a.Repo.Dir)
			var ask func([]initcmd.Candidate) (initcmd.Profile, error)
			if in := cmd.InOrStdin(); stdinIsTerminal(in) {
				ask = func(c []initcmd.Candidate) (initcmd.Profile, error) { return promptProfile(in, cmd.OutOrStdout(), c) }
			}
			p, why, err := initcmd.Choose(initProfiles, root, profileName, ask)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "profile %s (%s)\n", p.Name(), why)
			ctx, err := initcmd.NewContext(owner, name, a.DefaultBranch("origin"), initMinimum(version.Version), resolveActionSha(cmd), strings.TrimSuffix(version.Version, "-dev"))
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			files, plan, err := initcmd.Generate(p, root, ctx)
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
			if old, err := repoRoot.ReadFile(".idem/Dockerfile"); err == nil && initcmd.LacksProfileLine(old) {
				fmt.Fprintln(w, "note: the existing .idem/Dockerfile was written before profiles and has no `# idem-profile:` line. The new one has it, so the image inputs hash changes once: after the image workflow has built the new image, run `idem image bump`.")
			}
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
			fmt.Fprint(w, initcmd.Guidance(ctx, plan.Notes))
			return nil
		},
	}
	c.Flags().BoolVar(&force, "force", false, "overwrite files that already exist")
	c.Flags().StringVar(&profileName, "profile", "", "the language profile: "+initcmd.ProfileNames()+" (default: found from the files at the repository root)")
	return c
}

// initProfiles are the profiles init chooses from; a test swaps in others.
var initProfiles = initcmd.Profiles

// stdinIsTerminal says whether init can ask a question; a test turns it off.
var stdinIsTerminal = func(in io.Reader) bool {
	f, ok := in.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// promptProfile asks which of several matching profiles to write.
func promptProfile(in io.Reader, out io.Writer, cands []initcmd.Candidate) (initcmd.Profile, error) {
	fmt.Fprintln(out, "This repository matches more than one profile:")
	for i, c := range cands {
		fmt.Fprintf(out, "  %d) %s (%s)\n", i+1, c.Profile.Name(), strings.Join(c.Evidence, ", "))
	}
	r := bufio.NewReader(in)
	for {
		fmt.Fprintf(out, "Which one? [1-%d]: ", len(cands))
		line, err := r.ReadString('\n')
		if n, convErr := strconv.Atoi(strings.TrimSpace(line)); convErr == nil && n >= 1 && n <= len(cands) {
			return cands[n-1].Profile, nil
		}
		if err != nil {
			return nil, errors.New("no profile chosen: run `idem init --profile <name>`")
		}
	}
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

// initMinimum is the `idem:` minimum idem init writes for idem version v: v itself, or for an unversioned
// development build 0.4.0, the first release that reads every key the template writes (`heavy:`).
func initMinimum(v string) string {
	m := strings.TrimSuffix(v, "-dev")
	if m == "0.0.0" {
		m = "0.4.0"
	}
	return m
}
