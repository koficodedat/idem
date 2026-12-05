package postdeploy

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/verify"
)

// Git is the local repository reads and the one fetch the guards need.
type Git interface {
	Dirty() (int, error)
	Head() (string, error)
	Branch() (string, error) // current branch name, "" when detached
	// Fetch updates <remote>/<branch>. It stops when ctx ends, and at a bound of its own.
	Fetch(ctx context.Context, remote, branch string) error
	RevParse(ref string) (string, error)
	IsAncestor(ancestor, descendant string) (bool, error)
}

// GuardError is a refused run. Msg says what the person should do.
type GuardError struct{ Msg string }

func (e *GuardError) Error() string { return e.Msg }

func refuse(format string, a ...any) error { return &GuardError{Msg: fmt.Sprintf(format, a...)} }

// GuardInput is what the guards read. Targets use `origin` only.
type GuardInput struct {
	Git                        Git
	API                        API
	Target                     *config.Target
	Owner, Repo, DefaultBranch string
	Trusted                    []string // logins verify trusts
}

// CheckGuards enforces design §4.9 Guards and returns the subject of the run.
func CheckGuards(ctx context.Context, in GuardInput) (Subject, error) {
	switch in.Target.On {
	case "pull_request", "push":
	default:
		return Subject{}, fmt.Errorf("target %q: unknown trigger %q", in.Target.Name, in.Target.On)
	}
	n, err := in.Git.Dirty()
	if err != nil {
		return Subject{}, err
	}
	if n > 0 {
		return Subject{}, refuse("the working tree has %d uncommitted change(s): commit or stash them, then run idem again", n)
	}
	head, err := in.Git.Head()
	if err != nil {
		return Subject{}, err
	}
	s := Subject{Owner: in.Owner, Repo: in.Repo, Sha: head, On: in.Target.On}
	if in.Target.On == "push" {
		return s, checkPush(ctx, in, head)
	}
	pr, err := checkPullRequest(ctx, in, head)
	s.PR = pr
	return s, err
}

func originDefault(ctx context.Context, in GuardInput) (string, error) {
	if err := in.Git.Fetch(ctx, "origin", in.DefaultBranch); err != nil {
		return "", refuse("could not fetch origin/%s (%v): check the network and the remote, then run `git fetch origin %s`", in.DefaultBranch, err, in.DefaultBranch)
	}
	sha, err := in.Git.RevParse("origin/" + in.DefaultBranch)
	if err != nil {
		return "", refuse("origin/%s is missing (%v): run `git fetch origin %s`", in.DefaultBranch, err, in.DefaultBranch)
	}
	return sha, nil
}

func checkPush(ctx context.Context, in GuardInput, head string) error {
	b, err := in.Git.Branch()
	if err != nil {
		return err
	}
	if b == "" {
		return refuse("HEAD is detached: run `git switch %s`", in.DefaultBranch)
	}
	if b != in.DefaultBranch {
		return refuse("on: push runs from %s, but the current branch is %s: run `git switch %s`", in.DefaultBranch, b, in.DefaultBranch)
	}
	tip, err := originDefault(ctx, in)
	if err != nil {
		return err
	}
	if tip != head {
		return refuse("HEAD is not origin/%s: run `git pull --ff-only` (or `git push` if your commits are not pushed yet)", in.DefaultBranch)
	}
	return nil
}

func checkPullRequest(ctx context.Context, in GuardInput, head string) (int, error) {
	pulls, err := in.API.PullsForCommit(ctx, in.Owner, in.Repo, head)
	if err != nil {
		return 0, err
	}
	want := in.Owner + "/" + in.Repo
	var matches []int
	var seen []string
	for _, p := range pulls {
		if p.State != "open" || p.Head.Sha != head {
			continue
		}
		if p.Base.Ref != in.DefaultBranch || !strings.EqualFold(p.Base.Repo.FullName, want) {
			seen = append(seen, fmt.Sprintf("#%d into %s:%s", p.Number, bound(p.Base.Repo.FullName), bound(p.Base.Ref)))
			continue
		}
		matches = append(matches, p.Number)
	}
	if len(matches) > 1 {
		var nums []string
		for _, n := range matches {
			nums = append(nums, fmt.Sprintf("#%d", n))
		}
		return 0, refuse("more than one open pull request into %s:%s has %s as its head (%s): close all but one, then run idem again", want, in.DefaultBranch, head, strings.Join(nums, ", "))
	}
	if len(matches) == 0 && len(seen) > 0 {
		return 0, refuse("open pull requests have %s as their head, but none targets %s:%s (%s): retarget one to %s, or open a pull request into it with `gh pr create --base %s`", head, want, in.DefaultBranch, strings.Join(seen, ", "), in.DefaultBranch, in.DefaultBranch)
	}
	if len(matches) == 0 {
		return 0, refuse("no open pull request in %s has %s as its head: push this commit and run `gh pr create`. Targets use `origin` only, so a clone whose origin is a fork finds no pull request here", want, head)
	}
	pr := matches[0]
	base, err := originDefault(ctx, in)
	if err != nil {
		return 0, err
	}
	ok, err := in.Git.IsAncestor(base, head)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, refuse("origin/%s is not an ancestor of HEAD: run `git merge origin/%s` (or rebase), push, and run idem again", in.DefaultBranch, in.DefaultBranch)
	}
	statuses, err := in.API.Statuses(ctx, in.Owner, in.Repo, head)
	if err != nil {
		return 0, err
	}
	st := verify.Newest(statuses)
	if st == nil || st.State != "success" {
		return 0, refuse("the newest idem status on %s is not success: run `idem run` and push, then run idem again", head)
	}
	if login := st.CreatorLogin(); !slices.Contains(in.Trusted, login) {
		return 0, refuse("the idem status on %s was posted by %q, who is not in IDEM_TRUSTED (%v): run `idem run` on a trusted machine, or add the login to IDEM_TRUSTED", head, login, in.Trusted)
	}
	return pr, nil
}

// Recheck re-reads the ref a run is about and fails if it moved: a *GuardError only then. Not being able to read
// it is a plain error, so it is not reported as a moved ref.
func Recheck(ctx context.Context, in GuardInput, s Subject) error {
	if s.On == "push" {
		if err := in.Git.Fetch(ctx, "origin", in.DefaultBranch); err != nil {
			return fmt.Errorf("could not fetch origin/%s: %w", in.DefaultBranch, err)
		}
		tip, err := in.Git.RevParse("origin/" + in.DefaultBranch)
		if err != nil {
			return err
		}
		if tip != s.Sha {
			return refuse("origin/%s moved from %s to %s during the run: pull, then run idem again", in.DefaultBranch, s.Sha, tip)
		}
		return nil
	}
	p, err := in.API.Pull(ctx, s.Owner, s.Repo, s.PR)
	if err != nil {
		return err
	}
	if p.Head.Sha != s.Sha {
		return refuse("the head of pull request #%d moved from %s to %s during the run: run `idem run` on the new head, then run idem again", s.PR, s.Sha, p.Head.Sha)
	}
	return nil
}

// bound limits text from the API before it goes into a message.
func bound(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}
