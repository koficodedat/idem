package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
)

// gitRepo makes a repository with one commit and returns its top directory, its common dir and the commit.
func gitRepo(t *testing.T, files map[string]string) (dir, common, head string) {
	t.Helper()
	dir = t.TempDir()
	g := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	g("init", "-q", "-b", "main")
	g("config", "user.email", "t@example.com")
	g("config", "user.name", "t")
	g("config", "commit.gpgsign", "false")
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	g("add", "-A")
	g("commit", "-q", "-m", "x")
	return dir, g("rev-parse", "--path-format=absolute", "--git-common-dir"), g("rev-parse", "HEAD")
}

func runOf(common, main, sha string) api.Run {
	return api.Run{ID: "r-1", Sha: sha, Repo: api.RepoRef{CommonDir: common, MainDir: main},
		Source: api.Source{Kind: api.SourceLocalRepo, Path: common, Sha: sha}}
}

// The repository is found from the run alone, with the checkout the owner works in as its directory, so the run is
// named after the repo, as a sync run is.
func TestRepoForUsesTheMainCheckout(t *testing.T) {
	dir, common, sha := gitRepo(t, map[string]string{"a": "a"})
	r, err := repoFor(runOf(common, dir, sha))
	if err != nil {
		t.Fatal(err)
	}
	if !same(r.Dir, dir) || !same(r.CommonDir, common) {
		t.Errorf("repo %+v, want dir %s common %s", r, dir, common)
	}
}

// A linked worktree shares its common dir with the main checkout: the run may name either.
func TestRepoForAcceptsALinkedWorktree(t *testing.T) {
	dir, common, sha := gitRepo(t, map[string]string{"a": "a"})
	wt := filepath.Join(t.TempDir(), "wt")
	if out, err := exec.Command("git", "-C", dir, "worktree", "add", "-q", "--detach", wt, sha).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	r, err := repoFor(runOf(common, wt, sha))
	if err != nil || !same(r.CommonDir, common) {
		t.Fatalf("%+v %v", r, err)
	}
}

// The main checkout may be gone (moved, deleted). The commit is still in the common dir, which is all a run needs.
func TestRepoForWorksFromTheCommonDirAlone(t *testing.T) {
	_, common, sha := gitRepo(t, map[string]string{"a": "a"})
	for _, main := range []string{"", filepath.Join(t.TempDir(), "gone")} {
		r, err := repoFor(runOf(common, main, sha))
		if err != nil {
			t.Fatalf("main %q: %v", main, err)
		}
		if tree, err := r.Tree(sha); err != nil || len(tree) != 40 {
			t.Errorf("main %q: tree %q %v", main, tree, err)
		}
	}
}

// A main checkout that is another repository now (the path was reused) is not trusted.
func TestRepoForIgnoresAMainDirOfAnotherRepository(t *testing.T) {
	_, common, sha := gitRepo(t, map[string]string{"a": "a"})
	other, otherCommon, _ := gitRepo(t, map[string]string{"b": "b"})
	r, err := repoFor(runOf(common, other, sha))
	if err != nil {
		t.Fatal(err)
	}
	if same(r.CommonDir, otherCommon) || !same(r.CommonDir, common) {
		t.Errorf("repo %+v: took the other repository", r)
	}
}

func TestARunOfTheHubHasNoClockAndAlwaysQueuesWithoutALimit(t *testing.T) {
	o := runOptions(api.Run{Sha: "abc", Ranges: []string{"x..abc"}}, nil, nil)
	if o.RunLimit >= 0 || !o.AdmitAlways || !o.NoQueueLimit || o.Sha != "abc" || len(o.Ranges) != 1 || o.Native || o.NoReuse || len(o.Only) != 0 {
		t.Errorf("options %+v", o)
	}
	if o.HeavyGate != nil {
		t.Errorf("a run without a gate got one: %v", o.HeavyGate)
	}
}

// A view that is the hub's gate (policy: fair) is passed on to the scheduler; one that is not leaves the store's FIFO.
func TestTheViewOfAFairHubIsTheRunsHeavyGate(t *testing.T) {
	if o := runOptions(api.Run{Sha: "abc"}, nil, gateOf(&recView{})); o.HeavyGate != nil {
		t.Errorf("a view that is not a gate became one: %v", o.HeavyGate)
	}
	if o := runOptions(api.Run{Sha: "abc"}, nil, gateOf(gatedView{&recView{}})); o.HeavyGate == nil {
		t.Error("the hub's gate was not passed on")
	}
}

// logView is a view that keeps the log directory it is told, as the engine's does.
type logView struct {
	recView
	dir string
}

func (v *logView) LogDir(dir string) { v.dir = dir }

// The log directory a run's jobs write to is told to the hub's view when it can hold it; a view that cannot is skipped.
func TestTheLogDirGoesToTheViewThatKeepsIt(t *testing.T) {
	if logsOf(&recView{}) != nil {
		t.Error("a view that keeps no log dir was given a callback")
	}
	v := &logView{}
	logs := logsOf(v)
	if logs == nil {
		t.Fatal("no callback for a view that keeps the log dir")
	}
	logs("/w/alpha/.git/idem/logs/x/y")
	if v.dir != "/w/alpha/.git/idem/logs/x/y" {
		t.Errorf("view got %q", v.dir)
	}
}

func TestRepoForRefusesACommitThatIsNotThere(t *testing.T) {
	dir, common, _ := gitRepo(t, map[string]string{"a": "a"})
	_, err := repoFor(runOf(common, dir, strings.Repeat("0", 40)))
	if err == nil || !strings.Contains(err.Error(), "not in") {
		t.Errorf("err %v", err)
	}
	if _, err := repoFor(api.Run{Sha: "x"}); err == nil {
		t.Error("a run with no repository path was accepted")
	}
	if _, err := repoFor(runOf(filepath.Join(t.TempDir(), "none"), "", strings.Repeat("0", 40))); err == nil {
		t.Error("a missing repository was accepted")
	}
}
