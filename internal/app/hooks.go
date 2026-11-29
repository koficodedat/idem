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
	"github.com/koficodedat/idem/internal/runner"
)

// Exit codes the hooks return (design §5).
const (
	HookOK      = 0
	HookFailed  = 1
	HookRefused = 2
)

// PrePush is the pre-push hook: run the gates on the pushed commit before git sends it (design §2).
// remote is git's first argument (a remote name, or the URL for a bare-URL push).
func (a *App) PrePush(ctx context.Context, remote string, stdin io.Reader) int {
	data, err := io.ReadAll(stdin)
	if err != nil {
		fmt.Fprintf(a.Out, "idem: reading the pushed refs: %v\n", err)
		return HookRefused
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
	named := !strings.Contains(remote, "/") && !strings.Contains(remote, ":")
	branch := a.DefaultBranch(remote)
	var ranges []string
	for _, p := range pushes {
		r := git.SecretsRange(p, remote, branch, a.Repo.HasCommit(p.RemoteSha))
		if !named { // a bare URL has no remote-tracking refs to scan against
			r = git.SecretsRange(git.PushedRef{LocalSha: p.LocalSha, RemoteSha: p.RemoteSha}, "origin", a.DefaultBranch("origin"), a.Repo.HasCommit(p.RemoteSha))
		}
		ranges = appendUnique(ranges, r)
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
	case errors.Is(err, ErrTooOld), errors.Is(err, runner.ErrNotPinned):
		a.View.Footer("idem: " + err.Error())
		return HookRefused
	case out == nil:
		a.View.Footer("idem: " + err.Error())
		return HookRefused
	}
	res := out.Result
	failed := !res.OK || err != nil
	if failed {
		if r, onRemote := a.OnRemote(head); onRemote {
			// GitHub already has this commit (a re-push): a failure must supersede any earlier success.
			if perr := a.PostFailure(ctx, head, r, out.Tree, res.Failed(out.Config.JobOrder)); perr != nil {
				a.View.Note("idem: could not post the failure status: " + perr.Error())
			}
		}
		msg := "idem: FAILED in " + res.Duration.Round(100*time.Millisecond).String() + "; the push is cancelled"
		if err != nil {
			msg = "idem: " + err.Error() + "; the push is cancelled"
		}
		a.View.Footer(msg)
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
		rest := strings.TrimPrefix(f[2], "refs/remotes/")
		remote, branch, ok := strings.Cut(rest, "/")
		if !ok || branch == "HEAD" {
			continue
		}
		moves = append(moves, move{remote, f[1]})
	}
	seen := map[string]bool{}
	for _, m := range moves {
		key := m.remote + " " + m.sha
		if seen[key] || a.Store.Posted(m.sha) {
			continue
		}
		seen[key] = true
		if _, _, gh := a.Repo.RemoteRepo(m.remote); !gh {
			continue
		}
		if latest, err := a.Store.LatestFull(m.sha); err != nil || latest == nil || !latest.OK {
			continue // nothing this machine can vouch for: quiet (this hook also runs on every fetch)
		}
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		posted, why, err := a.Attest(pctx, m.sha, m.remote)
		cancel()
		switch {
		case err != nil:
			fmt.Fprintf(a.Out, "idem: could not post the status for %s (%v); run `idem attest %s`\n", short(m.sha), err, short(m.sha))
		case posted:
			fmt.Fprintf(a.Out, "idem: posted idem success for %s\n", short(m.sha))
		case why != "":
			fmt.Fprintf(a.Out, "idem: not posting for %s: %s\n", short(m.sha), why)
		}
	}
	return 0
}
