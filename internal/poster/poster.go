// Package poster posts the `idem` commit status the way a long-lived caller (the hub) must: only when something
// changed, never so often that the final status cannot be posted, and never in a way that hides a pass.
//
// Rules, in the order they are checked:
//   - A pending or error status never replaces a newest trusted success that names the same tree. A pending would
//     fail the CI check of a commit that passed, and an error would leave it red with no rerun. A failure may
//     replace it.
//   - A status identical (state and description) to the newest one in the context, when a trusted login posted that
//     one, is not posted again. If another account posted since, the repeat goes out and puts the result back.
//   - GitHub keeps at most 1,000 statuses per commit and context, and refuses more. A pending is refused once the
//     commit has MaxNonFinal statuses in the context (whoever posted them), or when the listing is so long that it
//     may have cut some off. So there is always room for the final status (success, failure, or error for no
//     verdict).
//
// The caller posts one status at a time for a commit (the hub's run serializes them); the checks and the post are not
// atomic against another poster.
package poster

import (
	"context"
	"errors"
	"fmt"

	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/status"
	"github.com/koficodedat/idem/internal/verify"
)

// MaxNonFinal is how many `idem` statuses a commit may have before only final ones go out. GitHub's limit is 1,000.
const MaxNonFinal = 900

// API is the GitHub surface the poster needs; *github.Client has it.
type API interface {
	Statuses(ctx context.Context, owner, repo, sha string) ([]github.Status, error)
	PostStatusURL(ctx context.Context, owner, repo, sha, state, description, statusContext, targetURL string) (int64, error)
}

// Poster posts statuses as Login.
type Poster struct {
	API   API
	Login string // the login the token posts as; always trusted here
	// Trusted are the logins verify trusts, besides Login (which is always trusted here).
	Trusted []string
}

// Post is one status to post under the `idem` context.
type Post struct {
	Owner, Repo, Sha string
	State            string // success, failure, error or pending
	Description      string // an idem/1 line; a pending or an error must name its tree
	TargetURL        string // optional
}

// Result says whether the status went out. When it did not, Why is the reason, short enough for a log line.
type Result struct {
	Posted bool
	ID     int64 // the new status, when Posted
	Why    string
}

// Why a status was not posted.
const (
	WhyUnchanged   = "unchanged"
	WhyKeptSuccess = "kept success"
	WhyLimit       = "status limit"
)

// PostIfChanged posts p unless one of the rules in the package comment says to leave the commit alone. That is a
// result, not an error.
func (pr Poster) PostIfChanged(ctx context.Context, p Post) (Result, error) {
	if pr.Login == "" {
		return Result{}, errors.New("poster: no login to post as")
	}
	var tree string
	switch p.State {
	case status.StateSuccess, status.StateFailure:
	case status.StatePending, status.StateError:
		n, ok := status.ParseNotice(p.Description)
		if !ok {
			return Result{}, fmt.Errorf("poster: a %s description must be an idem/1 line naming its tree: %q", p.State, p.Description)
		}
		tree = n.Tree
	default:
		return Result{}, fmt.Errorf("poster: unknown state %q", p.State)
	}
	all, err := pr.API.Statuses(ctx, p.Owner, p.Repo, p.Sha)
	if err != nil {
		return Result{}, err
	}
	trusted := append([]string{pr.Login}, pr.Trusted...)
	newest := verify.NewestBy(all, status.Context, trusted)
	if newest != nil && tree != "" && newest.State == status.StateSuccess {
		if a, ok := status.Parse(newest.Description); ok && a.OK && a.Tree == tree {
			return Result{Why: WhyKeptSuccess}, nil
		}
	}
	// The required check reads the newest status of anyone, so that one is what a repeat is compared with. It counts
	// as a repeat only when a trusted login posted it: verify ignores the rest.
	if last := verify.NewestIn(all, status.Context); last != nil && last.PostedBy(trusted) &&
		last.State == p.State && last.Description == p.Description {
		return Result{Why: WhyUnchanged}, nil
	}
	if p.State == status.StatePending {
		// The cap is per commit and context, whoever posted. A full listing may have cut older statuses off.
		if n := countContext(all); n >= MaxNonFinal || len(all) >= github.StatusListLimit {
			return Result{Why: fmt.Sprintf("%s: %d seen, the rest is kept for the final status", WhyLimit, n)}, nil
		}
	}
	id, err := pr.API.PostStatusURL(ctx, p.Owner, p.Repo, p.Sha, p.State, p.Description, status.Context, p.TargetURL)
	if err != nil {
		return Result{}, err
	}
	return Result{Posted: true, ID: id}, nil
}

// countContext counts the `idem` statuses, whoever posted them.
func countContext(statuses []github.Status) int {
	n := 0
	for _, s := range statuses {
		if s.Context == status.Context {
			n++
		}
	}
	return n
}
