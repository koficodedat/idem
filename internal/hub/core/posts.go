package core

import (
	"fmt"

	"github.com/koficodedat/idem/internal/hub/api"
)

// A status goes to every GitHub remote the sha was pushed to. Remotes that point at the same repository count once.

type target struct{ owner, repo string }

func targets(r api.Run) []target {
	pushed := map[string]bool{}
	for _, name := range r.Remotes {
		pushed[name] = true
	}
	var out []target
	seen := map[target]bool{}
	for _, g := range r.Repo.GitHub {
		t := target{g.Owner, g.Name}
		if pushed[g.Remote] && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// finalTargets is where the run's final status goes. A reuse run that ended as cancelled or superseded posts nothing:
// a pass record already covers its tree, and an error over a standing success would turn the check red (plan 17.3).
func finalTargets(r api.Run) []target {
	if r.Class == api.ClassReuse && (r.Outcome == api.OutcomeCancelled || r.Outcome == api.OutcomeSuperseded) {
		return nil
	}
	return targets(r)
}

// postID is stable: the same run, kind and remote always give the same id, so a repeated write is one file. It is
// built from the remote's name, not its place in a list, so a remote added later does not shift the others.
func postID(run api.Run, kind api.PostKind, t target) string {
	return fmt.Sprintf("%s-%s-%s_%s", run.ID, kind, t.owner, t.repo)
}

func entriesFor(run api.Run, kind api.PostKind, state api.PostState, text string, to []target) []api.OutboxEntry {
	var out []api.OutboxEntry
	for _, t := range to {
		out = append(out, api.OutboxEntry{
			ID: postID(run, kind, t), RunID: run.ID, Kind: kind, Sha: run.Sha, Tree: run.Tree, RunAt: run.Submitted, Clone: run.Repo.CommonDir,
			Owner: t.owner, Repo: t.repo, State: state, Text: text,
		})
	}
	return out
}

// finalState maps an outcome to the commit-status state: pass is success, failure is failure, and everything else
// (no verdict, cancelled, superseded, hub error) is error so that nothing stays pending.
func finalState(o api.Outcome) api.PostState {
	switch o {
	case api.OutcomePass:
		return api.PostSuccess
	case api.OutcomeFailure:
		return api.PostFailure
	}
	return api.PostError
}
