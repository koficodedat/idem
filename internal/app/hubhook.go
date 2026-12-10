package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/connect"
	"github.com/koficodedat/idem/internal/hub/runview"
)

// EnvSync set to 1 makes the hooks gate synchronously in a repo that is registered with the hub (plan 3.4).
const EnvSync = "IDEM_SYNC"

// hubConnect says how the hooks reach the hub. Tests replace it.
var hubConnect = connect.EnsureOptions

// nudgeTimeout bounds the reference-transaction nudge: git waits for that hook, so it never waits long.
const nudgeTimeout = time.Second

// HubEnabled reports whether this repo is registered with the hub (`idem hub add`: idem.hub=true in the repo's own
// config, shared by every worktree).
func (a *App) HubEnabled() bool { return a.Repo.CommonConfigTrue("idem.hub") }

// HubMode reports whether the hooks send this repo's pushes to the hub: registered, and IDEM_SYNC is not 1.
func (a *App) HubMode() bool { return os.Getenv(EnvSync) != "1" && a.HubEnabled() }

func (a *App) say(format string, args ...any) { fmt.Fprintf(a.Out, "idem: "+format+"\n", args...) }

// hubPushes splits git's ref lines into the branches to gate and the branches deleted. Tags are neither.
func hubPushes(refs []git.PushedRef) (pushes, deletes []git.PushedRef) {
	for _, r := range refs {
		if !strings.HasPrefix(r.RemoteRef, "refs/heads/") {
			continue
		}
		if git.IsZero(r.LocalSha) {
			deletes = append(deletes, r)
		} else {
			pushes = append(pushes, r)
		}
	}
	return pushes, deletes
}

// namedRemote reports whether remote is a configured remote name, not a bare URL.
func (a *App) namedRemote(remote string) bool {
	for _, r := range a.Remotes() {
		if r == remote {
			return true
		}
	}
	return false
}

// prePushHub is the pre-push hook of a repo in hub mode (plan 2.5, 3.1): each pushed branch becomes one run. A branch
// push returns once the run is on disk; a push to the default branch waits for the verdict.
func (a *App) prePushHub(ctx context.Context, remote string, refs []git.PushedRef) int {
	pushes, deletes := hubPushes(refs)
	if len(pushes) == 0 && len(deletes) == 0 {
		return HookOK // tags are not gated
	}
	opts, err := hubConnect()
	if err != nil {
		a.say("%v; the push is cancelled", err)
		return HookRefused
	}
	c, res, err := client.Ensure(ctx, opts)
	if err != nil {
		if len(pushes) == 0 {
			a.say("the hub is not running, so the runs of the deleted branch were not cancelled: idem hub start")
			return HookOK // a deletion gates nothing
		}
		a.say("%v", err)
		return HookRefused
	}
	if res.Notice != "" {
		a.say("%s", res.Notice)
	}
	// Submit first and say nothing until every branch is in: one refusal cancels the whole push in git, so nothing
	// may have been announced, and no deleted branch's run may have been cancelled, by then.
	subs, code := a.submitPushes(ctx, c, remote, pushes)
	if code != HookOK {
		return code
	}
	a.branchesDeleted(ctx, c, deletes)
	held := a.announce(subs)
	if len(held) == 0 {
		return HookOK
	}
	return a.holdPush(ctx, opts, c, held)
}

// submission is one branch the hub took: what was asked, and the answer.
type submission struct {
	held bool
	resp api.SubmitResponse
}

// announce prints what each submission became and returns the held ones, which the hook waits for.
func (a *App) announce(subs []submission) []api.SubmitResponse {
	var held []api.SubmitResponse
	for _, s := range subs {
		if s.held {
			fmt.Fprintln(a.Out, runview.HoldLine(s.resp))
			held = append(held, s.resp)
		} else {
			fmt.Fprint(a.Out, runview.Block(s.resp, true))
		}
	}
	return held
}

// branchesDeleted tells the hub; a failure is a note, since a deleted branch has nothing to gate.
func (a *App) branchesDeleted(ctx context.Context, c *client.Client, deletes []git.PushedRef) {
	for _, d := range deletes {
		if err := c.BranchDeleted(ctx, a.Repo.Dir, d.RemoteRef); err != nil {
			a.say("could not tell the hub that %s was deleted: %v", d.RemoteRef, err)
		}
	}
}

// heldBranch reports whether a push of branch to remote waits for its verdict: it may be the deploy branch. A wrong
// "no" lets code reach the deploy branch before it is tested, so the answer is the union of every sign: main and
// master (what most repos use, and what is assumed when nothing is known), init.defaultBranch, and the branch the
// remote's HEAD names, if known. A stale or missing origin/HEAD, or a push by URL, loses only that last sign.
func (a *App) heldBranch(remote, branch string) bool {
	if branch == "main" || branch == "master" {
		return true
	}
	if v, err := a.Repo.Run("config", "--get", "init.defaultBranch"); err == nil && v == branch {
		return true
	}
	name := a.remoteName(remote)
	return name != "" && a.remoteHead(name) == branch
}

// remoteName is the configured remote a push argument means: the name itself, or the remote whose URL it is (git
// passes the URL to the hook when the person pushed to one).
func (a *App) remoteName(remote string) string {
	if a.namedRemote(remote) {
		return remote
	}
	for _, name := range a.Remotes() {
		for _, key := range []string{"url", "pushurl"} {
			urls, err := a.Repo.Run("config", "--get-all", "remote."+name+"."+key)
			if err == nil && slices.Contains(strings.Split(urls, "\n"), remote) {
				return name
			}
		}
	}
	return ""
}

// remoteHead is the branch refs/remotes/<name>/HEAD names, or "" when it is not set.
func (a *App) remoteHead(name string) string {
	ref, err := a.Repo.Run("symbolic-ref", "--quiet", "refs/remotes/"+name+"/HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(ref, "refs/remotes/"+name+"/")
}

// HubRequest is the hub submission for one pushed branch (`idem submit` builds the same). A push to the remote's
// default branch is held. remote is a configured remote name, or "" (a bare URL names none).
func (a *App) HubRequest(remote string, p git.PushedRef) api.SubmitRequest {
	scan, remotes := "", []string(nil)
	if a.namedRemote(remote) {
		scan, remotes = remote, []string{remote}
	}
	isDefault := a.heldBranch(remote, strings.TrimPrefix(p.RemoteRef, "refs/heads/"))
	class := api.ClassNormal
	if isDefault {
		class = api.ClassHeld
	}
	return api.SubmitRequest{
		RepoPath: a.Repo.Dir, Sha: p.LocalSha, Ref: p.RemoteRef, Remotes: remotes,
		Ranges: []string{a.ScanRange(p.LocalSha, scan, p.RemoteSha)}, Class: class, DefaultBranch: isDefault,
	}
}

// submitPushes submits every branch, printing nothing for the ones that are taken. The first refusal stops it and
// prints its reason: the push is cancelled.
func (a *App) submitPushes(ctx context.Context, c *client.Client, remote string, pushes []git.PushedRef) ([]submission, int) {
	var subs []submission
	for _, p := range pushes {
		req := a.HubRequest(remote, p)
		resp, err := c.Submit(ctx, req)
		if err != nil {
			return nil, a.submitFailed(err)
		}
		subs = append(subs, submission{held: req.DefaultBranch, resp: resp})
	}
	return subs, HookOK
}

// submitFailed turns the hub's answer to a submission into the hook's message and exit code.
func (a *App) submitFailed(err error) int {
	var se *client.StatusError
	switch {
	case errors.As(err, &se) && se.Refused():
		fmt.Fprintln(a.Out, refusedFooter(se))
	case errors.As(err, &se) && se.Draining():
		a.say("the hub is restarting and takes no new runs; push again in a moment. The push is cancelled")
	default:
		a.say("the hub did not take this push (%v), so it is not gated and is cancelled. Gate it the old way: `IDEM_SYNC=1 git push`", err)
	}
	return HookRefused
}

// holdPush waits for each held run to reach its outcome, printing its progress, and returns the worst exit code: a
// failure, else not tested, else pass. There is no time limit; an interrupt leaves the runs in the hub.
func (a *App) holdPush(ctx context.Context, opts client.EnsureOptions, c *client.Client, held []api.SubmitResponse) int {
	f := &runview.Follower{
		Client: c,
		Emit:   func(line string) { fmt.Fprintln(a.Out, line) },
		Reconnect: func(ctx context.Context) (*client.Client, error) {
			next, _, err := client.Ensure(ctx, opts)
			return next, err
		},
	}
	code := HookOK
	for _, h := range held {
		run, err := f.Follow(ctx, h.Run.ID)
		if err != nil {
			return a.followFailed(ctx, h.Run, err)
		}
		fmt.Fprintln(a.Out, runview.Verdict(run))
		code = worseExit(code, runview.PushExit(run.Outcome))
	}
	if code != HookOK {
		a.say("the push is cancelled")
	}
	return code
}

// worseExit picks the exit code a person should act on first: a failure over not tested over pass.
func worseExit(a, b int) int {
	if a == HookFailed || b == HookFailed {
		return HookFailed
	}
	return max(a, b)
}

// followFailed is the hook's answer when it cannot see a held run to its end. The run stays in the hub.
func (a *App) followFailed(ctx context.Context, run api.Run, err error) int {
	follow := "idem wait " + runview.Short(run.Sha)
	if ctx.Err() != nil {
		a.say("stopped waiting; the run goes on in the hub. Follow it: %s. The push is cancelled", follow)
	} else {
		a.say("lost the hub while waiting (%v); the run is on disk. Follow it: %s. The push is cancelled", err, follow)
	}
	return HookRefused
}

// landing is a remote-tracking ref that moved to sha.
type landing struct{ remote, sha string }

// withRuns keeps the landings the hub holds a run for, once each. The hub makes <common>/idem/runs/<sha>/ when it
// accepts a run, so no directory means nothing is waiting.
func (a *App) withRuns(moves []landing) []landing {
	var out []landing
	for _, m := range moves {
		if fi, err := os.Stat(filepath.Join(a.Repo.CommonDir, "idem", "runs", m.sha)); err == nil && fi.IsDir() && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// nudgeLanded tells the hub that remote-tracking refs moved to shas it holds runs for, so it posts waiting statuses
// now instead of at its next retry (plan 3.2). Fire and forget: one dial and one second for the whole transaction,
// whatever the number of refs; silent when it fails; never blocks git.
func (a *App) nudgeLanded(ctx context.Context, moves []landing) {
	moves = a.withRuns(moves)
	if len(moves) == 0 || !a.HubMode() {
		return
	}
	opts, err := hubConnect()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, nudgeTimeout)
	defer cancel()
	o := opts.Options
	o.DialTimeout, o.CallTimeout = nudgeTimeout, nudgeTimeout
	c, err := client.Dial(ctx, o)
	if err != nil {
		return
	}
	for _, m := range moves {
		if c.LandedOn(ctx, m.remote, m.sha) != nil {
			return // the hub is slow or gone: the rest would only wait too
		}
	}
}
