package app

import (
	"fmt"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/git"
)

// Preflight is what a commit must have before any job can run: a .idem.yml that parses at the sha, an idem new
// enough for its `idem:` line, and no submodules. The errors are the ones the synchronous gate gives for the same
// faults, so a push says the same thing in both modes. The hub's validator calls it; nothing here runs a job.
func (a *App) Preflight(sha string) (*config.Config, error) {
	c, err := a.Config(sha)
	if err != nil {
		return nil, err
	}
	if err := a.CheckVersion(c); err != nil {
		return nil, err
	}
	link, err := a.Repo.Gitlink(sha)
	if err != nil {
		return nil, err
	}
	if link != "" {
		return nil, fmt.Errorf("%s: %w", link, git.ErrSubmodule)
	}
	return c, nil
}
