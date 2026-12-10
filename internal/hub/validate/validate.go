// Package validate is the hub's deep check of a submission (plan 2.5): the commit's .idem.yml parses, this idem meets
// its `idem:` line, and the tree has no submodules. The cheaper facts (the commit exists, the hub computes the tree,
// the repo ran `idem hub add`) are the resolver's, in internal/hub/accept. The checks are internal/app's own, so a push
// is refused with the words the synchronous gate uses.
package validate

import (
	"context"
	"io"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/hub/api"
)

// Validator implements server.Validator. The zero value uses this build's version.
type Validator struct {
	// Version is the idem version checked against `idem:`. Empty means this build's.
	Version string
}

// Validate refuses, with an *api.Refusal, a run whose commit cannot be gated. Any other error is the hub's own: the
// repo could not be opened.
func (v Validator) Validate(ctx context.Context, run api.Run) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := run.Repo.MainDir
	if dir == "" {
		dir = run.Repo.CommonDir
	}
	a, err := app.Open(dir, io.Discard)
	if err != nil {
		return err
	}
	if v.Version != "" {
		a.Version = v.Version
	}
	if _, err := a.Preflight(run.Sha); err != nil {
		return api.Refuse("%s", err.Error())
	}
	return nil
}
