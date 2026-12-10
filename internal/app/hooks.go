package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/runner"
)

// Exit codes the hooks return (design §5).
const (
	HookOK      = 0
	HookFailed  = 1
	HookRefused = 2
	// HookBusy: the machine had no room within limits.queue, a job was killed for memory twice, or a clock stopped a
	// job or kept it from starting (too slow on this machine, out of push time), with no job failing by itself (design
	// §4.8.5, §7.1).
	// Distinct from HookRefused so a script can tell "try again later" from "fix something".
	HookBusy = 3
)

// PrePush is the pre-push hook: run the gates on the pushed commit before git sends it (design §2).
// remote is git's first argument (a remote name, or the URL for a bare-URL push).
// slowFooter is the pre-push footer for a run that tested nothing because a clock or the hang rule stopped a job
// (design §4.8.5, §4.8.6), and what to do next: push again on a quieter machine, or, when only the hang rule stopped
// a job with the network on, raise `hang:` if the job waits on purpose.
func slowFooter(slow *runner.SlowError) string {
	next := " Push again when the machine is quieter" + slow.HangHint()
	if slow.Stop() == runner.StopNoProgress {
		next = " If the job waits on purpose, raise or turn off `hang:` in .idem.yml; else push again"
	}
	return "idem: " + slow.Error() + "; nothing was recorded or posted, and the push is cancelled." + next
}

func (a *App) PrePush(ctx context.Context, remote string, stdin io.Reader) int {
	data, err := io.ReadAll(stdin)
	if err != nil {
		fmt.Fprintf(a.Out, "idem: reading the pushed refs: %v\n", err)
		return HookRefused
	}
	if a.HubMode() {
		return a.prePushHub(ctx, remote, git.ParsePrePush(string(data)))
	}
	head, err := a.Repo.Head()
	if err != nil {
		fmt.Fprintf(a.Out, "idem: %v\n", err)
		return HookRefused
	}
	pushes, err := git.Select(git.ParsePrePush(string(data)), head)
	if err != nil {
		fmt.Fprintf(a.Out, "idem: %v\n", err)
		return HookRefused
	}
	if len(pushes) == 0 {
		return HookOK // tags and deletions are not gated
	}
	_, _, onGitHub := a.Repo.RemoteRepo(remote)
	named := a.namedRemote(remote)
	scanRemote := remote
	if !named {
		scanRemote = "" // a bare URL has no remote-tracking refs: scan against the remote sha or the whole history
	}
	var ranges []string
	for _, p := range pushes {
		ranges = appendUnique(ranges, a.ScanRange(p.LocalSha, scanRemote, p.RemoteSha))
	}
	out, err := a.Run(ctx, RunOptions{Sha: head, Ranges: ranges})
	defer a.View.Close()
	switch {
	case errors.Is(err, runner.ErrInputsChanged):
		a.View.Footer("idem: image inputs changed: the image for them builds on this PR; then `idem image bump` and push again. Pushing without a status.")
		return HookOK
	case errors.Is(err, runner.ErrImageMissing):
		a.View.Footer("idem: " + err.Error() + ". The hook never pulls (a first pull can take minutes); pull, then push again.")
		return HookRefused
	case load.IsRefusal(err):
		a.View.Footer("idem: " + err.Error() + " The push is cancelled; nothing was recorded or posted.")
		return HookBusy
	case runner.IsSlow(err):
		// A clock stopped a job or kept it from starting, and no job failed by itself: the machine's speed or the push's
		// time budget, not the code's verdict (design §4.8.5, §7.1).
		var slow *runner.SlowError
		errors.As(err, &slow)
		a.View.Footer(slowFooter(slow))
		return HookBusy
	case errors.Is(err, runner.ErrInterrupted):
		a.View.Footer("idem: " + err.Error() + "; nothing was recorded or posted, and the push is cancelled")
		return HookRefused
	case runner.IsNotTested(err):
		// Docker could not start a job's container, and no job failed: nothing was tested, recorded or posted.
		a.View.Footer("idem: " + err.Error() + "; nothing was recorded or posted, and the push is cancelled")
		return HookRefused
	case out == nil || runner.IsPrecondition(err):
		// Nothing ran (unpinned image, no image for this platform, idem too old, Docker failing at setup…):
		// nothing is recorded or posted, so another machine's valid status is never overwritten.
		a.View.Footer(refusedFooter(err))
		return HookRefused
	}
	res := out.Result
	failed := !res.OK || err != nil
	if failed {
		if onGitHub && named && a.Holds(remote, head) {
			// The pushed-to repo already has this commit (a re-push): a failure must supersede any earlier success.
			if perr := a.PostFailure(ctx, head, remote, out.Tree, res.Failed(out.Config.JobOrder)); perr != nil {
				a.View.Note("idem: could not post the failure status: " + perr.Error())
			}
		}
		// FAILED first, whatever else ended the run (the run deadline, a queue limit after the failure): a reader, often
		// an agent, must not take a failed gate for a time problem.
		msg := "idem: FAILED in " + res.Duration.Round(100*time.Millisecond).String()
		if err != nil {
			msg += " (" + err.Error() + ")"
		}
		if s := Stopped(res, out.Config.JobOrder); s != "" {
			msg += "; " + s
		}
		a.View.Footer(msg + "; the push is cancelled")
		return HookFailed
	}
	foot := "idem: passed in " + res.Duration.Round(100*time.Millisecond).String()
	switch {
	case !named:
		foot += ". Pushing to a URL updates no remote-tracking ref, so no status is posted: run `idem attest` after the push"
	case !onGitHub:
		foot += ". " + remote + " is not a GitHub repository: no status is posted"
	}
	a.View.Footer(foot)
	return HookOK
}

// refusedFooter is the line for a push that cannot be gated at all (a broken or too-new config, a submodule): the
// sync gate and the hub's validator both say it this way.
func refusedFooter(err error) string {
	return "idem: " + err.Error() + "; the push is cancelled (nothing ran)"
}

func appendUnique(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}

// ReferenceTransaction is the reference-transaction hook (state "committed"): when a remote-tracking ref moves
// to an attestable sha not yet posted, post success to that remote's GitHub repo. It never fails git: every
// path returns 0, and it does nothing at all for ordinary local ref updates.
func (a *App) ReferenceTransaction(ctx context.Context, state string, stdin io.Reader) int {
	if state != "committed" {
		return 0
	}
	type move struct{ remote, sha string }
	var moves []move
	sc := bufio.NewScanner(stdin)
	for sc.Scan() {
		f := strings.Split(sc.Text(), " ")
		if len(f) != 3 || !strings.HasPrefix(f[2], "refs/remotes/") || git.IsZero(f[1]) {
			continue
		}
		tracking := strings.TrimPrefix(f[2], "refs/remotes/")
		remote, ok := a.RemoteOf(tracking)
		if !ok || strings.HasSuffix(tracking, "/HEAD") {
			continue
		}
		moves = append(moves, move{remote, f[1]})
	}
	// One deadline for the whole transaction: git waits for this hook.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	seen := map[string]bool{}
	for _, m := range moves {
		if ctx.Err() != nil {
			fmt.Fprintf(a.Out, "idem: out of time; run `idem attest %s`\n", short(m.sha))
			continue
		}
		if seen[m.remote+" "+m.sha] {
			continue
		}
		seen[m.remote+" "+m.sha] = true
		a.nudgeLanded(ctx, m.remote, m.sha)
		// Cheapest checks first: this hook also runs on fetches.
		if latest, err := a.Store.LatestFull(m.sha); err != nil || latest == nil || !latest.OK {
			continue // nothing this machine can vouch for: quiet
		}
		owner, name, gh := a.Repo.RemoteRepo(m.remote)
		if !gh || a.Store.Posted(owner, name, m.sha) {
			continue
		}
		posted, why, err := a.attest(ctx, m.sha, m.remote, false) // git waits for this hook: no waiting for ci
		switch {
		case err != nil:
			fmt.Fprintf(a.Out, "idem: could not post the status for %s (%v); run `idem attest %s`\n", short(m.sha), err, short(m.sha))
		case posted:
			fmt.Fprintf(a.Out, "idem: posted idem success for %s to %s/%s\n", short(m.sha), owner, name)
		case why != "":
			fmt.Fprintf(a.Out, "idem: not posting for %s: %s\n", short(m.sha), why)
		}
	}
	return 0
}
