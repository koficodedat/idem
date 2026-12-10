package policy

import (
	"slices"
	"sort"

	"github.com/koficodedat/idem/internal/hub/api"
)

// settle returns the decisions for the first rule that has any. The rules are derived from the snapshot alone, not
// from the event, so they also repair the state after a crash that came between two writes.
func settle(runs []api.Run, set Settings) []Decision {
	if ds := supersede(runs, set); len(ds) > 0 {
		return ds
	}
	if ds := attach(runs); len(ds) > 0 {
		return ds
	}
	return resolveAttached(runs)
}

// shortSha is the sha as shown in a status: seven characters.
func shortSha(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// older reports whether a was submitted before b. Equal times fall back to the id so the order is total.
func older(a, b api.Run) bool {
	if !a.Submitted.Equal(b.Submitted) {
		return a.Submitted.Before(b.Submitted)
	}
	return a.ID < b.ID
}

type branchKey struct{ dir, ref string }

// replaced reports whether the run was ended by a newer push or by hand; such a run is no evidence that a newer
// push of its branch existed.
func replaced(r api.Run) bool {
	return r.Outcome == api.OutcomeSuperseded || r.Outcome == api.OutcomeCancelled
}

// supersede ends the older runs of a branch when a newer push with another tree exists. Never on the default
// branch. Never a run whose tree equals the newest push's tree: that run is attached to, not cancelled.
func supersede(runs []api.Run, set Settings) []Decision {
	newest := map[branchKey]api.Run{}
	for _, r := range runs {
		k := branchKey{r.Repo.CommonDir, r.Ref}
		if r.Branch() == "" || replaced(r) {
			continue
		}
		if cur, ok := newest[k]; !ok || older(cur, r) {
			newest[k] = r
		}
	}
	var out []Decision
	for _, r := range runs {
		n, ok := newest[branchKey{r.Repo.CommonDir, r.Ref}]
		if !ok || !supersedable(r, n) {
			continue
		}
		switch {
		case r.State == api.StateQueued:
			out = append(out, supersedeDecision(OpFinish, r, n))
		case r.State.Active() && !set.KeepRunning:
			out = append(out, supersedeDecision(OpInterrupt, r, n))
		}
	}
	return out
}

func supersedable(r, newest api.Run) bool {
	return r.ID != newest.ID && r.Sha != newest.Sha && r.Tree != newest.Tree &&
		!r.DefaultBranch && !newest.DefaultBranch && older(r, newest)
}

func supersedeDecision(op Op, r, by api.Run) Decision {
	return Decision{Op: op, RunID: r.ID, Outcome: api.OutcomeSuperseded, Reason: "superseded", By: by.Sha,
		Detail: "cancelled: superseded by " + shortSha(by.Sha)}
}

// attach lets a waiting run with the tree of an older live run in the same repo take that run's result. A held
// run never waits on a normal run: someone is waiting on the push.
func attach(runs []api.Run) []Decision {
	ordered := slices.Clone(runs)
	sort.SliceStable(ordered, func(i, j int) bool { return older(ordered[i], ordered[j]) })
	taken := map[string]bool{} // runs attached in this pass are not hosts
	var out []Decision
	for _, y := range ordered {
		if y.State != api.StateQueued || y.AttachedTo != "" {
			continue
		}
		for _, h := range ordered {
			if canHost(h, y) && !taken[h.ID] {
				out = append(out, Decision{Op: OpAttach, RunID: y.ID, By: h.ID})
				taken[y.ID] = true
				break
			}
		}
	}
	return out
}

func canHost(h, y api.Run) bool {
	live := h.State == api.StateQueued || h.State.Active()
	return live && h.Outcome == api.OutcomeNone && h.AttachedTo == "" && h.ID != y.ID &&
		h.Repo.CommonDir == y.Repo.CommonDir && h.Tree == y.Tree && older(h, y) &&
		!(isHeld(y) && !isHeld(h))
}

// resolveAttached gives each attached run its host's result, or sets it free when the host will not have one.
func resolveAttached(runs []api.Run) []Decision {
	var out []Decision
	for _, c := range runs {
		if c.State != api.StateQueued || c.AttachedTo == "" {
			continue
		}
		h, ok := find(runs, c.AttachedTo)
		switch {
		case !ok || replaced(h):
			out = append(out, Decision{Op: OpRelease, RunID: c.ID})
		case h.Outcome == api.OutcomeNone && isHeld(c) && !isHeld(h):
			// The run became held after it attached (a default-branch push merged into it). Someone waits on it, so
			// it must not wait on a normal run's turn.
			out = append(out, Decision{Op: OpRelease, RunID: c.ID})
		case h.Outcome != api.OutcomeNone:
			out = append(out, Decision{Op: OpFinish, RunID: c.ID, Outcome: h.Outcome, Reason: h.Reason, Detail: h.Detail})
		}
	}
	return out
}

// Merge folds a second submission of the same sha into the run that exists. The remotes are joined (existing first),
// so every remote the sha was pushed to gets its status. A push of the sha to the default branch, or one that asks
// for the held class, makes the run held: it goes to the front and is never superseded. Nothing else changes: not
// the id, the state or the submit time.
//
// A reuse run keeps its class. A pass record already covers its tree, so it posts no pending status; held would
// make it post one over that pass. On the default branch it still is never superseded and goes to the front
// (isHeld looks at the default-branch flag too).
func Merge(existing, in api.Run) api.Run {
	out := existing
	out.Remotes = slices.Clone(existing.Remotes)
	for _, name := range in.Remotes {
		if !slices.Contains(out.Remotes, name) {
			out.Remotes = append(out.Remotes, name)
		}
	}
	out.Repo.GitHub = slices.Clone(existing.Repo.GitHub)
	for _, g := range in.Repo.GitHub {
		if !slices.ContainsFunc(out.Repo.GitHub, func(x api.GitHubRemote) bool { return x.Remote == g.Remote }) {
			out.Repo.GitHub = append(out.Repo.GitHub, g)
		}
	}
	if in.DefaultBranch && !existing.DefaultBranch {
		out.DefaultBranch, out.Ref = true, in.Ref
	}
	if isHeld(in) && existing.Class != api.ClassReuse {
		out.Class = api.ClassHeld
	}
	return out
}

// FindDuplicate returns the live run of this sha in this repo, if any. A run that ended as cancelled or superseded
// is not live for this purpose: pushing the sha again starts a new run. A done run is not live either.
func FindDuplicate(runs []api.Run, commonDir, sha string) (api.Run, bool) {
	for _, r := range runs {
		if r.Repo.CommonDir == commonDir && r.Sha == sha && !r.State.Terminal() && !replaced(r) {
			return r, true
		}
	}
	return api.Run{}, false
}
