package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/record"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/status"
)

func openApp(cmd *cobra.Command) (*app.App, error) {
	a, err := app.Open(".", cmd.OutOrStdout())
	if err != nil {
		return nil, &ExitError{Code: ExitUsage, Err: err}
	}
	return a, nil
}

func signalContext(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

func resolveSha(a *app.App, args []string) (string, error) {
	ref := "HEAD"
	if len(args) > 0 {
		ref = args[0]
	}
	sha, err := a.Repo.Run("rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", &ExitError{Code: ExitUsage, Err: fmt.Errorf("%s is not a commit", ref)}
	}
	return sha, nil
}

// statusRemote is a GitHub remote that holds sha (or origin when it is a GitHub remote).
func statusRemote(a *app.App, sha string) string {
	if rs := a.RemotesHolding(sha); len(rs) > 0 {
		return rs[0]
	}
	if _, _, ok := a.Repo.RemoteRepo("origin"); ok {
		return "origin"
	}
	return ""
}

func newRun() *cobra.Command {
	var native, keep bool
	var parallel int
	c := &cobra.Command{
		Use:   "run [job...]",
		Short: "Run the jobs on HEAD (all of them, or the named ones and their needs)",
		Long: "Runs the commit's jobs from .idem.yml. A full container run records a pass when green; if the commit\n" +
			"is already on GitHub it posts the idem status (success or failure) and reruns a failed PR check.\n" +
			"Named jobs and --native runs never post.",
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			defer a.View.Close()
			ctx, stop := signalContext(cmd)
			defer stop()
			sha, err := a.Repo.Head()
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			ranges := []string{a.ScanRange(sha, statusRemote(a, sha), "")}
			ro := app.RunOptions{Sha: sha, Only: args, Native: native, Keep: keep, Parallel: parallel, Ranges: ranges}
			if native { // only a host run joins the hub's order; a container run is the sync path, unchanged
				ro.Leaser = hubLeaser(ctx, "run --native", a.Repo.Dir, cmd.ErrOrStderr())
			}
			out, runErr := a.Run(ctx, ro)
			if out == nil || runner.IsPrecondition(runErr) {
				return &ExitError{Code: ExitUsage, Err: runErr} // nothing ran: nothing recorded or posted
			}
			if runner.IsNotTested(runErr) {
				// Docker could not start a job's container, and no job failed: not tested, so exit 2 like a run that
				// could not start, and nothing recorded or posted (design §7.1).
				return &ExitError{Code: ExitUsage, Err: fmt.Errorf("%w; nothing was recorded or posted", runErr)}
			}
			if load.IsRefusal(runErr) {
				return &ExitError{Code: ExitRefused, Err: runErr} // the machine ended it: not a failed gate, nothing recorded
			}
			if runner.IsSlow(runErr) {
				// A clock stopped a job or kept it from starting, and no job failed: too slow on this machine, or out of push
				// time, not tested (design §4.8.5, §7.1).
				var slow *runner.SlowError
				errors.As(runErr, &slow)
				return &ExitError{Code: ExitRefused, Err: fmt.Errorf("%w; nothing was recorded or posted%s", runErr, slow.HangHint())}
			}
			if errors.Is(runErr, runner.ErrInterrupted) {
				return &ExitError{Code: ExitUsage, Err: fmt.Errorf("%w; nothing was recorded or posted", runErr)}
			}
			res := out.Result
			ok := res.OK && runErr == nil
			verdict := fmt.Sprintf("idem: %s in %s", map[bool]string{true: "passed", false: "FAILED"}[ok], res.Duration.Round(1e8))
			if s := app.Stopped(res, out.Config.JobOrder); s != "" {
				verdict += "; " + s // not started or cancelled: never named as failed (design §4.8.5)
			}
			if native {
				verdict += " (native: no pass record, no status)"
			}
			a.View.Footer(verdict)
			if !native && !res.Partial {
				for _, remote := range a.RemotesHolding(sha) {
					if ok {
						posted, why, err := a.Attest(ctx, sha, remote)
						switch {
						case err != nil:
							a.View.Note("idem: could not post: " + err.Error())
						case posted:
							a.View.Note("idem: posted idem success to " + remote)
						default:
							a.View.Note("idem: not posting: " + why)
						}
					} else if err := a.PostFailure(ctx, sha, remote, out.Tree, res.Failed(out.Config.JobOrder)); err != nil {
						a.View.Note("idem: could not post the failure: " + err.Error())
					} else {
						a.View.Note("idem: posted idem failure to " + remote)
					}
				}
			}
			if runErr != nil {
				// FAILED first, whatever else ended the run (the run deadline, a queue limit after the failure), as the
				// hook's footer says it: a reader must not take a failure for a time problem.
				return &ExitError{Code: ExitFailed, Err: fmt.Errorf("FAILED (%w)", runErr)}
			}
			if !ok {
				return &ExitError{Code: ExitFailed}
			}
			return nil
		},
	}
	c.Flags().BoolVar(&native, "native", false, "run on this machine instead of in containers (fast; never posts)")
	c.Flags().BoolVar(&keep, "keep", false, "keep the run's volume and containers for debugging")
	c.Flags().IntVar(&parallel, "parallel", 2, "jobs to run at once within a wave")
	return c
}

func newAttest() *cobra.Command {
	var remote string
	c := &cobra.Command{
		Use:   "attest [commit]",
		Short: "Post the idem success status from this machine's records",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			sha, err := resolveSha(a, args)
			if err != nil {
				return err
			}
			if remote == "" {
				remote = statusRemote(a, sha)
			}
			if remote == "" {
				return &ExitError{Code: ExitUsage, Err: errors.New("no GitHub remote holds this commit; push it first, or pass --remote")}
			}
			if _, _, gh := a.Repo.RemoteRepo(remote); !gh {
				return &ExitError{Code: ExitUsage, Err: fmt.Errorf("remote %s is not a github.com repository", remote)}
			}
			posted, why, err := a.Attest(cmd.Context(), sha, remote)
			if err != nil {
				return &ExitError{Code: ExitFailed, Err: err}
			}
			if !posted {
				return &ExitError{Code: ExitRefused, Err: fmt.Errorf("not attesting %s: %s", sha[:7], why)}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "posted idem success for %s to %s: %s\n", sha[:7], remote, why)
			return nil
		},
	}
	c.Flags().StringVar(&remote, "remote", "", "remote whose GitHub repository gets the status (default: the one holding the commit)")
	return c
}

type statusReport struct {
	Sha     string              `json:"sha"`
	Tree    string              `json:"tree"`
	Pass    *record.Pass        `json:"pass,omitempty"`
	Latest  *record.Run         `json:"latestFullRun,omitempty"`
	Posted  bool                `json:"posted"`
	GitHub  *status.Attestation `json:"github,omitempty"`
	GHState string              `json:"githubState,omitempty"`
	GHLogin string              `json:"githubPoster,omitempty"`
	// Queue is this repository's runs waiting for the machine (design §4.8.5).
	Queue []load.WaiterView `json:"queue,omitempty"`
	// Hub is the hub's view of this commit; set only in a repo that sends its pushes to the hub.
	Hub *hubState `json:"hub,omitempty"`
}

// queuedLine is the status line of a queued job: which job and commit, then why it waits. Two commits can wait for
// the same reason. The position is given unless the reason already says it ("queued behind ..., position 2"). A
// heavy job's position is its place in the heavy lane, not in the whole queue.
func queuedLine(q load.WaiterView) string {
	who := q.Repo
	if q.Job != "" {
		who += " " + q.Job
	}
	if q.Sha != "" {
		who += " @ " + short7(q.Sha)
	}
	pos := fmt.Sprintf("position %d", q.Position)
	if q.Lane == string(sched.Heavy) && q.LanePosition > 0 {
		pos = fmt.Sprintf("heavy lane position %d", q.LanePosition)
	}
	switch {
	case q.Why == "":
		return fmt.Sprintf("queued: %s is waiting for the machine, %s (idem load shows who has it)", who, pos)
	case strings.Contains(q.Why, ", position "):
		return fmt.Sprintf("queued: %s: %s (idem load shows who has it)", who, q.Why)
	default:
		return fmt.Sprintf("queued: %s, %s: %s (idem load shows who has it)", who, pos, q.Why)
	}
}

func short7(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func newStatus() *cobra.Command {
	var asJSON bool
	var compare string
	c := &cobra.Command{
		Use:   "status [commit]",
		Short: "Show this machine's records and the GitHub status for a commit",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			sha, err := resolveSha(a, args)
			if err != nil {
				return err
			}
			rep := statusReport{Sha: sha, Pass: a.Store.ReadPass(sha)}
			if r := statusRemote(a, sha); r != "" {
				if owner, name, ok := a.Repo.RemoteRepo(r); ok {
					rep.Posted = a.Store.Posted(owner, name, sha)
				}
			}
			rep.Tree, _ = a.Repo.Tree(sha)
			rep.Latest, _ = a.Store.LatestFull(sha)
			rep.Queue = a.QueuedRuns()
			if r := statusRemote(a, sha); r != "" {
				if st, err := a.GitHubStatus(cmd.Context(), sha, r); err == nil && st != nil {
					rep.GHState, rep.GHLogin = st.State, st.CreatorLogin()
					if att, ok := status.Parse(st.Description); ok {
						rep.GitHub = &att
					}
				}
			}
			rep.Hub = hubStateFor(cmd.Context(), a, sha)
			if compare != "" {
				return compareOutputs(cmd, rep.Pass, compare)
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(rep)
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "commit %s  tree %s\n", sha[:7], rep.Tree[:7])
			if rep.Pass != nil {
				fmt.Fprintf(w, "pass record: %s on %s, idem %s, %ds%s\n", rep.Pass.StartedAt.Format("2006-01-02 15:04"), rep.Pass.Image.Platform, rep.Pass.Idem, rep.Pass.DurationMs/1000, reusedNote(rep.Pass))
				for _, j := range rep.Pass.Jobs {
					for o, h := range j.Outputs {
						fmt.Fprintf(w, "  %s %s %s\n", j.Name, o, h)
					}
				}
			} else {
				fmt.Fprintln(w, "pass record: none")
			}
			if rep.Latest != nil {
				fmt.Fprintf(w, "latest full run: %s, %s%s\n", rep.Latest.At.Local().Format("2006-01-02 15:04"), map[bool]string{true: "passed", false: "failed"}[rep.Latest.OK], failedNote(rep.Latest.Failed))
			}
			for _, q := range rep.Queue {
				fmt.Fprintln(w, queuedLine(q))
			}
			switch {
			case rep.GHState == "":
				fmt.Fprintln(w, "GitHub: no idem status")
			default:
				fmt.Fprintf(w, "GitHub: %s by %s\n", rep.GHState, rep.GHLogin)
			}
			printHubState(w, rep.Hub)
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	c.Flags().StringVar(&compare, "compare", "", "compare output checksums with another machine's pass record file")
	return c
}

func reusedNote(p *record.Pass) string {
	if p.ReusedFrom == "" {
		return ""
	}
	return " (reused from " + p.ReusedFrom[:7] + ")"
}

func failedNote(f []string) string {
	if len(f) == 0 {
		return ""
	}
	return ": " + strings.Join(f, ", ")
}

func compareOutputs(cmd *cobra.Command, mine *record.Pass, file string) error {
	if mine == nil {
		return &ExitError{Code: ExitUsage, Err: errors.New("no pass record for this commit here")}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return &ExitError{Code: ExitUsage, Err: err}
	}
	var theirs record.Pass
	if err := json.Unmarshal(b, &theirs); err != nil {
		return &ExitError{Code: ExitUsage, Err: fmt.Errorf("%s: %w", file, err)}
	}
	collect := func(p record.Pass) map[string]string {
		m := map[string]string{}
		for _, j := range p.Jobs {
			for o, h := range j.Outputs {
				m[j.Name+" "+o] = h
			}
		}
		return m
	}
	a, b2 := collect(*mine), collect(theirs)
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b2 {
		keys[k] = true
	}
	var names []string
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	w := cmd.OutOrStdout()
	fmt.Fprintf(w, "this machine: %s · theirs: %s\n", mine.Image.Platform, theirs.Image.Platform)
	same := true
	for _, k := range names {
		mark := "="
		if a[k] != b2[k] {
			mark, same = "≠", false
		}
		fmt.Fprintf(w, "  %s %s\n      here   %s\n      theirs %s\n", mark, k, a[k], b2[k])
	}
	if !same {
		return &ExitError{Code: ExitFailed}
	}
	return nil
}

func newHook() *cobra.Command {
	h := &cobra.Command{Use: "hook", Short: "Entry points for the git hooks", Hidden: true}
	h.AddCommand(&cobra.Command{
		Use:  "pre-push <remote> [url]",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := app.Open(".", cmd.ErrOrStderr())
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			ctx, stop := signalContext(cmd)
			defer stop()
			if code := a.PrePush(ctx, args[0], cmd.InOrStdin()); code != 0 {
				return &ExitError{Code: code}
			}
			return nil
		},
	}, &cobra.Command{
		Use:  "reference-transaction <state>",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := app.Open(".", cmd.ErrOrStderr())
			if err != nil {
				return nil // never fail git
			}
			a.ReferenceTransaction(cmd.Context(), args[0], cmd.InOrStdin())
			return nil
		},
	})
	return h
}

func newHooks() *cobra.Command {
	h := &cobra.Command{Use: "hooks", Short: "Install idem's git hooks"}
	var dir string
	var force bool
	install := &cobra.Command{
		Use:   "install",
		Short: "Write the hooks into .githooks/ and point core.hooksPath at it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			written, err := a.InstallHooks(dir, force)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			for _, p := range written {
				fmt.Fprintln(cmd.OutOrStdout(), "wrote "+p)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "core.hooksPath = "+dir)
			return nil
		},
	}
	install.Flags().StringVar(&dir, "dir", ".githooks", "hooks directory, relative to the checkout")
	install.Flags().BoolVar(&force, "force", false, "replace hooks idem didn't write")
	h.AddCommand(install)
	return h
}
