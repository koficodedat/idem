package app

import (
	"fmt"
	"os"
	"path/filepath"
)

// HooksState is what git will run as hooks in this checkout.
type HooksState struct {
	Path    string // core.hooksPath as git expands it ("" when unset); the hooks directory
	Problem string // why the pre-push hook will not run, or ""
	NoRefTx bool   // the directory holds no executable reference-transaction hook (pushes then post no status)
}

// CheckHooks reads core.hooksPath the way git does (any config level, "~" expanded, a relative path taken from the
// checkout's top level) and reports whether the pre-push hook can run. A path that no longer exists, as after a
// move of the repo, makes git skip every hook without a word.
func (a *App) CheckHooks() HooksState {
	path, _ := a.Repo.Run("config", "--type=path", "core.hooksPath")
	if path == "" {
		return HooksState{Problem: "core.hooksPath is not set"}
	}
	dir := path
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(a.Repo.Dir, dir)
	}
	st := HooksState{Path: path}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		st.Problem = fmt.Sprintf("core.hooksPath %s does not exist, so git runs no hooks", dir)
		return st
	}
	st.Problem = hookProblem(filepath.Join(dir, "pre-push"))
	st.NoRefTx = hookProblem(filepath.Join(dir, "reference-transaction")) != ""
	return st
}

// hookProblem is "" when path is an executable file, else what is wrong with it.
func hookProblem(path string) string {
	fi, err := os.Stat(path)
	switch {
	case err != nil:
		return "there is no " + filepath.Base(path) + " hook in " + filepath.Dir(path)
	case fi.IsDir() || fi.Mode()&0o111 == 0:
		return "the " + filepath.Base(path) + " hook in " + filepath.Dir(path) + " is not executable, so git skips it"
	}
	return ""
}
