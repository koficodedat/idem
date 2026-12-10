package worker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/hub/api"
)

// repoFor finds the repository a run is about, from the run alone. A run names the repository's common dir (the
// identity, shared by all worktrees) and the main checkout. The checkout is the better directory: a run is named after
// it, as a sync run is. When it is gone or is another repository now, the common dir does: all a run reads is the pinned
// commit, and git reads objects from a git dir as well as from a checkout.
func repoFor(run api.Run) (*git.Repo, error) {
	common := run.Source.Path
	if common == "" {
		common = run.Repo.CommonDir
	}
	if common == "" {
		return nil, errors.New("the run names no repository")
	}
	r := checkout(run.Repo.MainDir, common)
	if r == nil {
		if st, err := os.Stat(common); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("repository %s is not there", common)
		}
		r = &git.Repo{Dir: common, CommonDir: common, GitDir: common}
	}
	if !r.HasCommit(run.Sha) {
		return nil, fmt.Errorf("commit %s is not in %s", short(run.Sha), common)
	}
	return r, nil
}

// checkout opens dir when it is a checkout of the repository whose common dir is common.
func checkout(dir, common string) *git.Repo {
	if dir == "" {
		return nil
	}
	r, err := git.Open(dir)
	if err != nil || !same(r.CommonDir, common) {
		return nil
	}
	return r
}

// same reports whether two paths are one directory, links resolved.
func same(a, b string) bool {
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		ra = filepath.Clean(a)
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		rb = filepath.Clean(b)
	}
	return ra == rb
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
