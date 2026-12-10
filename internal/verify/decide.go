// Package verify is the GitHub Actions side of idem (design §7.3): it accepts the `idem` commit status only when
// a trusted login posted a success naming the commit's real tree, a platform pinned in .idem.yml and an idem
// version at or above the repo's minimum.
package verify

import (
	"fmt"
	"slices"
	"sort"

	"golang.org/x/mod/semver"

	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/status"
)

// Verdict kinds.
const (
	Pass = "pass"
	Fail = "fail"
	Wait = "wait"
)

// Verdict is the outcome of one decision.
type Verdict struct {
	Kind    string
	Message string
}

// Rules are what an accepted status must satisfy, read from the commit's .idem.yml and the repo settings.
type Rules struct {
	Trusted   []string // logins allowed to post
	Platforms []string // platforms pinned in .idem.yml
	MinIdem   string   // .idem.yml `idem:`, "" for no minimum
}

// Input is everything the pure decision needs.
type Input struct {
	Sha      string
	Tree     string // the commit's real tree
	Rules    Rules
	Own      []github.Status
	MergedPR *MergedPR // main only: the PR merged as this commit, nil while unknown
	IsMain   bool
	TimedOut bool
}

// MergedPR is the head of the PR merged as a main commit, with its statuses.
type MergedPR struct {
	HeadSha  string
	Statuses []github.Status
}

// Newest returns the newest `idem` status (GitHub lists newest first; sorted anyway), or nil.
func Newest(statuses []github.Status) *github.Status {
	return NewestIn(statuses, status.Context)
}

// NewestIn returns the newest status under statusContext, or nil.
func NewestIn(statuses []github.Status, statusContext string) *github.Status {
	return newest(statuses, statusContext, func(github.Status) bool { return true })
}

// NewestBy returns the newest status under statusContext that one of logins posted (case-insensitive), or nil.
// No logins means no status.
func NewestBy(statuses []github.Status, statusContext string, logins []string) *github.Status {
	return newest(statuses, statusContext, func(s github.Status) bool { return s.PostedBy(logins) })
}

func newest(statuses []github.Status, statusContext string, keep func(github.Status) bool) *github.Status {
	var ours []github.Status
	for _, s := range statuses {
		if s.Context == statusContext && keep(s) {
			ours = append(ours, s)
		}
	}
	if len(ours) == 0 {
		return nil
	}
	sort.SliceStable(ours, func(i, j int) bool {
		if !ours[i].CreatedAt.Equal(ours[j].CreatedAt) {
			return ours[i].CreatedAt.After(ours[j].CreatedAt)
		}
		return ours[i].ID > ours[j].ID
	})
	return &ours[0]
}

// Judgments that are not a verdict: what judge returns when the commit has no result yet.
const (
	kindNone    = "none"    // nothing usable has been posted
	kindPending = "pending" // a trusted login says idem has the commit and has not finished
)

// unresolved says a judgment decided nothing: no status, or a pending one.
func unresolved(v Verdict) bool { return v.Kind == kindNone || v.Kind == kindPending }

// judge reads the newest status against a tree: "pass", "fail", "pending" (a trusted login's pending for this
// tree) or "none" (nothing usable yet). The newest status from a trusted login decides, so a newer one from any
// other account cannot hide a pass. When no trusted login has posted, the newest status of anyone is read, to say
// why it is refused. Only a trusted login's pending counts; any other pending is ignored.
func judge(statuses []github.Status, tree string, r Rules) Verdict {
	s := NewestBy(statuses, status.Context, r.Trusted)
	if s == nil {
		s = Newest(statuses)
	}
	if s == nil {
		return Verdict{kindNone, "no idem status yet"}
	}
	desc := s.Description
	login := s.CreatorLogin()
	trusted := s.PostedBy(r.Trusted)
	switch s.State {
	case status.StatePending:
		if n, ok := status.ParseNotice(desc); ok && n.Tree == tree && trusted {
			return Verdict{kindPending, fmt.Sprintf("Waiting for the local idem run (%s). This is not a failure: "+
				"the check is red until idem has finished, and idem reruns it by itself when it posts a pass "+
				"(a push run is named, not rerun: rerun it yourself then)", n.Detail)}
		}
		return Verdict{kindNone, "no idem status yet"}
	case status.StateFailure:
		return Verdict{Fail, "the local run failed: " + desc}
	case status.StateError:
		if trusted {
			return Verdict{Fail, "idem did not test this commit: " + desc}
		}
		return Verdict{Fail, "the local run failed: " + desc}
	case status.StateSuccess:
	default:
		return Verdict{Fail, "unexpected status state " + s.State}
	}
	if !trusted {
		return Verdict{Fail, fmt.Sprintf("status posted by %q, who is not in IDEM_TRUSTED (%v)", login, r.Trusted)}
	}
	a, ok := status.Parse(desc)
	if !ok {
		return Verdict{Fail, fmt.Sprintf("status description is not idem/1: %q", desc)}
	}
	if a.Tree != tree {
		return Verdict{Fail, fmt.Sprintf("tree mismatch: the status names %s, the commit has %s", a.Tree, tree)}
	}
	if !a.OK {
		return Verdict{Fail, "the local run failed: " + desc}
	}
	if !slices.Contains(r.Platforms, a.Platform) {
		return Verdict{Fail, fmt.Sprintf("the run used %s, which .idem.yml doesn't pin (%v)", a.Platform, r.Platforms)}
	}
	if r.MinIdem != "" && semver.Compare("v"+a.Version, "v"+r.MinIdem) < 0 {
		return Verdict{Fail, fmt.Sprintf("the run used idem %s; .idem.yml requires at least %s", a.Version, r.MinIdem)}
	}
	return Verdict{Pass, "attested: " + desc}
}

// Decide is the verifier's pure core; the caller polls and calls it each time (ported from beta's decide.ts).
func Decide(in Input) Verdict {
	own := judge(in.Own, in.Tree, in.Rules)
	if !unresolved(own) {
		return own
	}
	if in.IsMain && in.MergedPR != nil {
		// The PR merged as this commit: squash-merging an up-to-date head keeps its tree.
		via := judge(in.MergedPR.Statuses, in.Tree, in.Rules)
		note := fmt.Sprintf(" (via merged PR head %s)", short(in.MergedPR.HeadSha))
		switch via.Kind {
		case Pass:
			return Verdict{Pass, via.Message + note}
		case Fail:
			hint := ""
			if len(via.Message) > 13 && via.Message[:13] == "tree mismatch" {
				hint = fmt.Sprintf(". The PR wasn't up to date with main when merged: on main, run `idem run` (it attests %s), then rerun this job", short(in.Sha))
			}
			return Verdict{Fail, via.Message + note + hint}
		}
	}
	if own.Kind == kindPending && (!in.IsMain || in.MergedPR != nil || in.TimedOut) {
		// Fail at once, with time left or not: waiting would only spend minutes on a result that is hours away.
		// On main with no merged PR known yet, GitHub may not have linked it: keep polling for its pass.
		return Verdict{Fail, own.Message}
	}
	if in.TimedOut {
		return Verdict{Fail, fmt.Sprintf("no idem status for %s. Check this commit out and run `idem run`: it posts the status and reruns this job", short(in.Sha))}
	}
	return Verdict{Wait, "waiting for the idem status"}
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
