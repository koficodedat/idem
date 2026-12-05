package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/postdeploy"
	"github.com/koficodedat/idem/internal/record"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/status"
	"github.com/koficodedat/idem/internal/verify"
)

// PostDeployOptions select a post-deploy attempt (design §4.9).
type PostDeployOptions struct {
	Target string
	// URL is --url: it replaces the target's url, may be http, and makes the attempt post nothing. The guards
	// still apply. "" means the target's own url.
	URL      string
	Parallel int
}

// PostDeployOutcome is how the attempt ended and the run record written for it. Run is empty when no attempt
// began (a guard failed).
type PostDeployOutcome struct {
	Outcome postdeploy.Outcome
	Run     record.Run
}

// jobSession is a target's one workspace: a *runner.Session outside tests.
type jobSession interface {
	postdeploy.Jobber
	Close()
}

// postTimeout bounds one status post. Posts run past a cancel (Ctrl-C) so the final status still goes out.
const postTimeout = 15 * time.Second

// PostDeployTargets names the targets of sha's .idem.yml in file order.
func (a *App) PostDeployTargets(sha string) ([]string, error) {
	c, err := a.Config(sha)
	if err != nil {
		return nil, err
	}
	return c.TargetOrder, nil
}

// PostDeploy runs one target on HEAD (design §4.9): it checks the guards, opens the target's workspace, runs the
// steps through postdeploy.Run and writes a post-deploy run record. A failed guard posts nothing and returns exit
// 2 with no record. An error means nothing was attempted: a bad target, config or origin, or no workspace.
func (a *App) PostDeploy(ctx context.Context, o PostDeployOptions) (*PostDeployOutcome, error) {
	g := a.repoGit
	if g == nil {
		g = targetGit{a.Repo}
	}
	sha, err := g.Head()
	if err != nil {
		return nil, err
	}
	c, err := a.Config(sha)
	if err != nil {
		return nil, err
	}
	if err := a.CheckVersion(c); err != nil {
		return nil, err
	}
	t, ok := c.Targets[o.Target]
	if !ok {
		if len(c.TargetOrder) == 0 {
			return nil, fmt.Errorf("unknown post-deploy target %q: %s at %s defines none", o.Target, config.FileName, short(sha))
		}
		return nil, fmt.Errorf("unknown post-deploy target %q (known: %s)", o.Target, strings.Join(c.TargetOrder, ", "))
	}
	fail := func(err error) (*PostDeployOutcome, error) { // the hint goes with every non-zero exit (§4.9)
		a.hint(t)
		return nil, err
	}
	owner, name, ok := a.Repo.RemoteRepo("origin")
	if !ok {
		return fail(errors.New("origin is not a github.com repository: post-deploy targets use origin only"))
	}
	tree, err := a.Repo.Tree(sha)
	if err != nil {
		return fail(err)
	}
	gh, err := a.github(ctx)
	if err != nil {
		return fail(err)
	}
	gin := postdeploy.GuardInput{Git: g, API: gh, Target: t, Owner: owner, Repo: name,
		DefaultBranch: a.DefaultBranch("origin")}
	if t.On == "pull_request" { // only this guard reads the trusted logins
		if gin.Trusted, err = trustedLogins(ctx, gh, owner, name); err != nil {
			return a.refused(t, err), nil
		}
	}
	subject, err := postdeploy.CheckGuards(ctx, gin)
	if err != nil {
		return a.refused(t, err), nil
	}
	if subject.Sha != sha {
		// The config and the workspace are sha's, the status and the recheck subject.Sha's: they must agree.
		return a.refused(t, fmt.Errorf("HEAD moved from %s to %s while starting: run idem post-deploy again", short(sha), short(subject.Sha))), nil
	}

	override := o.URL != ""
	if override {
		cp := *t
		cp.URL = o.URL
		t = &cp
	}
	url, err := postdeploy.Expand(t.URL, postdeploy.Vars{Sha: sha, PR: subject.PR})
	if err != nil {
		return fail(fmt.Errorf("post-deploy.%s.url: %w", t.Name, err))
	}
	env, err := postdeploy.ExpandEnv(t.Env, postdeploy.Vars{URL: url, Sha: sha, PR: subject.PR})
	if err != nil {
		return fail(fmt.Errorf("post-deploy.%s: %w", t.Name, err))
	}

	runID := record.NewRunID(a.Now())
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = config.DefaultTargetTimeout
	}
	clock := postdeploy.NewClock(timeout, nil) // starts at the first step, so opening the workspace is not counted
	mon := a.Monitor(runID)
	mon.Sha = sha
	if c.Limits.Queue > 0 {
		mon.Queue = c.Limits.Queue // the repo's own wait beats the user config's
	}
	mon.Start()
	defer mon.Stop()
	header := fmt.Sprintf("idem %s · %s @ %s · post-deploy %s · %s", a.Version, filepath.Base(a.Repo.Dir), short(sha), t.Name, url)
	if override {
		header += " (--url: no status is posted)"
	}
	a.View.Header(header)
	if !override {
		// A legacy context is the config's to name, and a pull request's only with the default branch's consent
		// (design §4.9): say which contexts this run will post.
		if legacy, why := a.trustedLegacy(g, t, gin.DefaultBranch); legacy != t.LegacyContext {
			cp := *t
			cp.LegacyContext = legacy
			t = &cp
			if why != "" {
				a.View.Note(why)
			}
		}
		posts := status.TargetContext(t.Name)
		if t.LegacyContext != "" {
			posts += " and " + t.LegacyContext
		}
		a.View.Note("will post " + posts)
	}
	open := a.openSession
	if open == nil {
		open = a.openTargetSession
	}
	sess, err := open(ctx, runner.Options{
		Monitor: mon,
		Repo:    a.Repo, Config: c, Sha: sha, Tree: tree, Mode: plan.Full, Parallel: o.Parallel, Docker: a.Docker,
		View: a.View, RunID: runID, LockDir: a.LockDir, LogDir: a.Store.LogsDir(sha, runID),
		Alive: holderAlive(a.Docker), CAFile: os.Getenv("IDEM_CA"), Env: env, Pause: clock.Pause, RunLimit: -1,
		Builtins: map[string]runner.Builtin{"idem/secrets": a.secretsBuiltin(sha, []string{a.ScanRange(sha, "origin", "")}, runID)},
	})
	if err != nil {
		return fail(err)
	}
	defer sess.Close()

	in := postdeploy.Input{Target: t, Name: t.Name, Subject: subject, Tree: tree, Version: a.Version, API: gh,
		Hosted: postdeploy.NewHosted(), Jobs: sess, Clock: clock, Guards: gin, Override: override, Out: a.Out}
	if a.hosted != nil {
		in.Hosted = a.hosted
	} else if override {
		in.Hosted = postdeploy.NewHostedInsecure()
	}
	if !override {
		in.Post = a.targetPost(ctx, gh, subject, t, url)
	}
	out := &PostDeployOutcome{Outcome: postdeploy.Run(ctx, in)}
	out.Run = record.Run{ID: runID, Sha: sha, Kind: record.KindPostDeploy, Target: t.Name, Mode: record.ModeContainer,
		OK: out.Outcome.Exit == 0, At: a.Now().UTC(), Failed: out.Outcome.Failed, Steps: stepRecs(out.Outcome.Steps),
		Tree: tree, Idem: a.Version}
	if err := a.Store.WriteRun(out.Run); err != nil {
		return out, fmt.Errorf("writing the run record: %w", err)
	}
	_ = a.Store.Prune(a.Now(), c.Retention)
	return out, nil
}

// trustedLegacy is the legacy context t may post (design §4.9), "" for none, and why t's own was dropped, if it was.
// A push target runs on origin/<branch>, so its config is the default branch's. A pull_request target's config is
// its author's: its legacy-context counts only when the config at origin/<branch>, as the guards fetched it,
// declares the same one for the same target and trigger, compared without regard to case. The default branch's spelling is
// the one posted.
func (a *App) trustedLegacy(g postdeploy.Git, t *config.Target, branch string) (string, string) {
	if t.LegacyContext == "" || t.On == "push" {
		return t.LegacyContext, ""
	}
	why := func(detail string) string {
		return fmt.Sprintf("legacy-context %s is not declared for target %s on origin/%s%s, so it is not posted", t.LegacyContext, t.Name, branch, detail)
	}
	base, err := g.RevParse("origin/" + branch)
	if err != nil {
		return "", why(" (" + firstLine(err) + ")")
	}
	c, err := a.Config(base)
	if err != nil {
		return "", why(" (" + firstLine(err) + ")")
	}
	if bt, ok := c.Targets[t.Name]; ok && bt.On == t.On && strings.EqualFold(bt.LegacyContext, t.LegacyContext) {
		return bt.LegacyContext, ""
	}
	return "", why("")
}

// firstLine is err's message up to its first newline, for a one-line note.
func firstLine(err error) string {
	s, _, _ := strings.Cut(err.Error(), "\n")
	return s
}

// refused ends an attempt whose guards failed: nothing is posted or recorded, exit 2, with the target's hint.
func (a *App) refused(t *config.Target, err error) *PostDeployOutcome {
	fmt.Fprintf(a.Out, "post-deploy %s: %v\n", t.Name, err)
	a.hint(t)
	return &PostDeployOutcome{Outcome: postdeploy.Outcome{Exit: 2, Reason: err.Error()}}
}

func (a *App) hint(t *config.Target) {
	if t.Hint != "" {
		fmt.Fprintf(a.Out, "hint: %s\n", t.Hint)
	}
}

// trustedLogins are the logins whose idem status a pull_request target accepts, resolved as verify resolves them
// (design §7.3): IDEM_TRUSTED when set, else the repo's owner when that is a user.
func trustedLogins(ctx context.Context, gh *github.Client, owner, repo string) ([]string, error) {
	listed := verify.ParseTrusted(os.Getenv("IDEM_TRUSTED"))
	ownerType := ""
	if len(listed) == 0 {
		var err error
		if ownerType, err = gh.OwnerType(ctx, owner, repo); err != nil {
			return nil, fmt.Errorf("could not read who owns %s/%s, to know whose idem status to trust: %w", owner, repo, err)
		}
	}
	logins, err := verify.Trusted(listed, owner, ownerType)
	if err != nil {
		// verify's advice is for Actions; this command reads the environment of this shell.
		return nil, fmt.Errorf("%s is an organization: export IDEM_TRUSTED=login1,login2 in this shell, naming the logins whose machines may post the idem status", owner)
	}
	return logins, nil
}

// statusPoster posts a commit status that links to a URL, and reads a commit's statuses. *github.Client
// satisfies it.
type statusPoster interface {
	PostStatusURL(ctx context.Context, owner, repo, sha, state, description, statusContext, targetURL string) (int64, error)
	Statuses(ctx context.Context, owner, repo, sha string) ([]github.Status, error)
}

// targetPost posts the target's status, linking to targetURL, and the same under its legacy context when set. t's
// legacy context is the one trustedLegacy allowed, not the unchecked one from HEAD's config.
// Each post holds the sha's post lock for that post only, and outlives a cancelled ctx (bounded by postTimeout) so
// Ctrl-C still posts the final error. It posts under no other context: a legacy context that the config check
// would refuse (idem's own, say) makes every post fail.
//
// The returned func belongs to one attempt. It remembers the id of its pending on idem/<target>. Before a final
// state it checks, under the lock, that this pending is still the newest status there; if a newer attempt has
// posted pending since, it posts nothing under either context and returns postdeploy.ErrSuperseded. A failure to
// read the statuses refuses the post too.
func (a *App) targetPost(ctx context.Context, api statusPoster, s postdeploy.Subject, t *config.Target, targetURL string) func(state, desc string) error {
	main := status.TargetContext(t.Name)
	contexts := []string{main}
	if t.LegacyContext != "" {
		if err := config.CheckLegacyContext(t.LegacyContext); err != nil {
			return func(string, string) error { return fmt.Errorf("legacy-context: %w", err) }
		}
		contexts = append(contexts, t.LegacyContext)
	}
	var pendingID int64
	return func(state, desc string) error {
		return a.Store.WithPostLock(s.Sha, func() error {
			if state != "pending" {
				if err := a.stillNewest(ctx, api, s, main, pendingID); err != nil {
					return err
				}
			}
			for _, sc := range contexts {
				pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postTimeout)
				id, err := api.PostStatusURL(pctx, s.Owner, s.Repo, s.Sha, state, desc, sc, targetURL)
				cancel()
				if err != nil {
					return fmt.Errorf("%s: %w", sc, err)
				}
				if sc == main && state == "pending" {
					pendingID = id
				}
			}
			return nil
		})
	}
}

// stillNewest checks that the newest status on statusContext for the sha is this attempt's pending, pendingID.
func (a *App) stillNewest(ctx context.Context, api statusPoster, s postdeploy.Subject, statusContext string, pendingID int64) error {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postTimeout)
	defer cancel()
	list, err := api.Statuses(pctx, s.Owner, s.Repo, s.Sha)
	if err != nil {
		return fmt.Errorf("%s: could not read the statuses to check for a newer attempt: %w", statusContext, err)
	}
	if n := verify.NewestIn(list, statusContext); pendingID == 0 || n == nil || n.ID != pendingID {
		return fmt.Errorf("%s: %w", statusContext, postdeploy.ErrSuperseded)
	}
	return nil
}

// openTargetSession opens a container session for a target, after checking Docker answers.
func (a *App) openTargetSession(ctx context.Context, o runner.Options) (jobSession, error) {
	platform, err := a.Docker.ServerPlatform(ctx)
	if err != nil {
		return nil, fmt.Errorf("Docker isn't answering (%v). Start Docker Desktop, OrbStack or Colima, or run `idem doctor`", err)
	}
	_, _ = a.Docker.Reap(ctx, docker.PIDAlive)
	o.Platform = platform
	s, err := runner.Open(ctx, o)
	if err != nil {
		return nil, err // never a typed nil in the interface
	}
	return s, nil
}

func stepRecs(steps []postdeploy.StepRec) []record.StepRec {
	var out []record.StepRec
	for _, s := range steps {
		out = append(out, record.StepRec{Kind: s.Kind, Name: s.Name, Ms: s.Ms, OK: s.OK})
	}
	return out
}

// targetGit is the guards' view of the local repository.
type targetGit struct{ r *git.Repo }

func (g targetGit) Dirty() (int, error)     { return g.r.Dirty() }
func (g targetGit) Head() (string, error)   { return g.r.Head() }
func (g targetGit) Branch() (string, error) { return g.r.Run("branch", "--show-current") }

// fetchTimeout bounds one fetch of the guards or the recheck, so a remote that stops answering cannot hold the
// attempt, and its final status, forever.
var fetchTimeout = 2 * time.Minute

// Fetch updates <remote>/<branch> with an explicit refspec, so it works whatever the remote's fetch config says.
// It stops when ctx ends or after fetchTimeout.
func (g targetGit) Fetch(ctx context.Context, remote, branch string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, fetchTimeout, fmt.Errorf("no answer from %s within %s", remote, fetchTimeout))
	defer cancel()
	_, err := g.r.RunContext(ctx, "fetch", "--quiet", "--no-tags", "--end-of-options", remote,
		"+refs/heads/"+branch+":refs/remotes/"+remote+"/"+branch)
	return err
}

func (g targetGit) RevParse(ref string) (string, error) {
	return g.r.Run("rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
}

// IsAncestor reports whether ancestor is an ancestor of descendant (or the same commit).
func (g targetGit) IsAncestor(ancestor, descendant string) (bool, error) {
	err := g.r.Command("merge-base", "--is-ancestor", "--end-of-options", ancestor, descendant).Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor %s %s: %w", ancestor, descendant, err)
}
