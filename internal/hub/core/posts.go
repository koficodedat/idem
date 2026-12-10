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

// postID is stable: the same run, kind and remote always give the same id, so a repeated write is one file.
func postID(run api.Run, kind api.PostKind, i int) string {
	return fmt.Sprintf("%s-%s-%d", run.ID, kind, i)
}

func entriesFor(run api.Run, kind api.PostKind, state api.PostState, text string) []api.OutboxEntry {
	var out []api.OutboxEntry
	for i, t := range targets(run) {
		out = append(out, api.OutboxEntry{
			ID: postID(run, kind, i), RunID: run.ID, Kind: kind, Sha: run.Sha, Tree: run.Tree,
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
