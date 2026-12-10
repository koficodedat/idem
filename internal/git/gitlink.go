package git

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Gitlink returns the path of the first gitlink (a submodule) in the commit's tree, or "" when there is none.
// WriteTreeTar refuses the same trees; this answers without reading any file.
func (r *Repo) Gitlink(sha string) (string, error) {
	if !objectID.MatchString(sha) {
		return "", fmt.Errorf("not a full object id: %q", sha)
	}
	list, err := r.Run("ls-tree", "-r", "-z", "--full-tree", "--end-of-options", sha)
	if err != nil {
		return "", err
	}
	for _, rec := range strings.Split(list, "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if ok && strings.HasPrefix(meta, "160000 ") {
			return p, nil
		}
	}
	return "", nil
}

// CommonConfigTrue reports whether key is "true" in the repo's own config file (the common dir's, so every worktree
// sees it). Global and system config do not count: one stray setting there must not switch on every repo.
func (r *Repo) CommonConfigTrue(key string) bool {
	v, err := r.Run("config", "--file", filepath.Join(r.CommonDir, "config"), "--get", key)
	return err == nil && strings.EqualFold(v, "true")
}
