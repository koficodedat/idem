package gh

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/record"
)

// With no RepoDir the poster uses the run's own repository: the git common dir its outbox entry names (Clone), which is
// the one directory every checkout and linked worktree of a repository shares, and where the hook keeps its markers.
func TestTheEntrysCloneIsTheRepositoryWhenThereIsNoRepoDir(t *testing.T) {
	common := t.TempDir()
	f := newGitHub(t)
	p, _ := newPoster(t, f)
	e := entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s")
	e.Clone = common
	deliver(t, p, e)
	p.Wait()
	if !(record.Store{Dir: filepath.Join(common, "idem")}).Posted("o", "r", sha) {
		t.Error("the success is not marked in the run's repository")
	}
}

// A repository directory that is not there is not made: the post goes out without the lock, says so, and leaves
// nothing behind where the repository was.
func TestAMissingRepositoryDirectoryIsNotCreated(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	f := newGitHub(t)
	var log bytes.Buffer
	p, _ := newPoster(t, f, func(o *Options) { o.Log = &log })
	e := entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s")
	e.Clone = missing
	deliver(t, p, e)
	p.Wait()
	if len(f.posts()) != 1 {
		t.Errorf("posts %v", f.posts())
	}
	if exists(missing) {
		t.Errorf("%s was created", missing)
	}
	if !bytes.Contains(log.Bytes(), []byte("no post lock")) {
		t.Errorf("log %q does not say the lock was skipped", log.String())
	}
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A file is not a repository either.
func TestARepositoryPathThatIsAFileGetsNoLock(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	writeFile(t, file)
	f := newGitHub(t)
	p, _ := newPoster(t, f, func(o *Options) { o.RepoDir = func(string) string { return file } })
	deliver(t, p, entry(api.PostFinal, api.PostFailure, "failed: e2e"))
	if len(f.posts()) != 1 {
		t.Errorf("posts %v", f.posts())
	}
}
