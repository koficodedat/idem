package accept

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
)

// git runs git in dir for a test and returns trimmed stdout.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=alpha", "GIT_AUTHOR_EMAIL=alpha@example.com",
		"GIT_COMMITTER_NAME=alpha", "GIT_COMMITTER_EMAIL=alpha@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo makes a repo with one commit on main and returns its top level (symlinks resolved), its common dir and
// the commit.
func newRepo(t *testing.T) (dir, common, sha string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "one")
	return dir, filepath.Join(dir, ".git"), git(t, dir, "rev-parse", "HEAD")
}

func runOf(common, sha, id string) api.Run {
	return api.Run{ID: id, Sha: sha, Repo: api.RepoRef{CommonDir: common}, PinRef: "refs/idem/hub/" + id, State: api.StateQueued}
}

func TestAcceptPinsTheShaAndMakesTheRunsDir(t *testing.T) {
	_, common, sha := newRepo(t)
	r := runOf(common, sha, "r-1")
	if err := New().Accept(r); err != nil {
		t.Fatal(err)
	}
	if got := git(t, common, "rev-parse", r.PinRef); got != sha {
		t.Errorf("pin points at %s, want %s", got, sha)
	}
	ents, err := os.ReadDir(filepath.Join(common, "idem", "runs", sha))
	if err != nil || len(ents) != 0 {
		t.Errorf("runs dir: %v, %d entries; want an empty directory", err, len(ents))
	}
}

func TestAcceptKeepsWhatIsInTheRunsDir(t *testing.T) {
	_, common, sha := newRepo(t)
	dir := filepath.Join(common, "idem", "runs", sha)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().Accept(runOf(common, sha, "r-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "keep")); err != nil {
		t.Errorf("accept removed a record: %v", err)
	}
}

func TestAcceptTwiceIsHarmless(t *testing.T) {
	_, common, sha := newRepo(t)
	p := New()
	r := runOf(common, sha, "r-1")
	for i := 0; i < 2; i++ {
		if err := p.Accept(r); err != nil {
			t.Fatalf("accept %d: %v", i, err)
		}
	}
}

func TestAcceptFailsWhenTheShaIsNotThere(t *testing.T) {
	_, common, _ := newRepo(t)
	err := New().Accept(runOf(common, strings.Repeat("a", 40), "r-1"))
	if err == nil {
		t.Fatal("pinning a commit that does not exist must fail")
	}
}

func TestAcceptFromALinkedWorktreeUsesTheMainCommonDir(t *testing.T) {
	dir, common, sha := newRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, dir, "worktree", "add", "-q", "-b", "side", wt)
	git(t, dir, "config", "idem.hub", "true") // one setting in the common config covers every worktree
	res, err := Git{}.Resolve(context.Background(), api.SubmitRequest{RepoPath: wt, Sha: sha, Ref: "refs/heads/side"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Repo.CommonDir != common {
		t.Errorf("common dir %q, want the main repo's %q", res.Repo.CommonDir, common)
	}
}

func TestReleaseDeletesThePinAndIsRepeatable(t *testing.T) {
	_, common, sha := newRepo(t)
	p := New()
	r := runOf(common, sha, "r-1")
	if err := p.Accept(r); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := p.Release(r); err != nil {
			t.Fatalf("release %d: %v", i, err)
		}
	}
	if refs := git(t, common, "for-each-ref", "refs/idem/hub/"); refs != "" {
		t.Errorf("pin still there: %s", refs)
	}
}

func TestSweepReleasesOnlyRunsWhoseOutcomeIsDecided(t *testing.T) {
	_, common, sha := newRepo(t)
	p := New()
	queued, posting, done := runOf(common, sha, "r-q"), runOf(common, sha, "r-p"), runOf(common, sha, "r-d")
	posting.State, done.State = api.StatePosting, api.StateDone
	for _, r := range []api.Run{queued, posting, done} {
		if err := p.Accept(r); err != nil {
			t.Fatal(err)
		}
	}
	if errs := p.Sweep([]api.Run{queued, posting, done}, nil); len(errs) != 0 {
		t.Fatal(errs)
	}
	refs := git(t, common, "for-each-ref", "--format=%(refname)", "refs/idem/hub/")
	if refs != "refs/idem/hub/r-q" {
		t.Errorf("refs left: %q, want only the queued run's pin", refs)
	}
}

func TestReconcileRemovesPinsOfRunsThatAreGone(t *testing.T) {
	_, common, sha := newRepo(t)
	p := New()
	live, gone := runOf(common, sha, "r-live"), runOf(common, sha, "r-gone")
	for _, r := range []api.Run{live, gone} {
		if err := p.Accept(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := New().Reconcile([]api.Run{live}, nil); err != nil {
		t.Fatal(err)
	}
	refs := git(t, common, "for-each-ref", "--format=%(refname)", "refs/idem/hub/")
	if refs != "refs/idem/hub/r-live" {
		t.Errorf("refs left: %q", refs)
	}
}

func TestResolveFillsTheRunFromGit(t *testing.T) {
	dir, common, sha := newRepo(t)
	git(t, dir, "config", "idem.hub", "true")
	git(t, dir, "remote", "add", "origin", "https://github.com/acme/alpha.git")
	git(t, dir, "remote", "add", "other", "https://example.org/x/y.git")
	run, err := Git{}.Resolve(context.Background(), api.SubmitRequest{
		RepoPath: dir, Sha: strings.ToUpper(sha), Ref: "refs/heads/feature-x", Remotes: []string{"origin", "other"},
		Class: api.ClassHeld, DefaultBranch: true, Ranges: []string{"a..b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantTree := git(t, dir, "rev-parse", sha+"^{tree}")
	if run.Sha != sha || run.Tree != wantTree || run.Ref != "refs/heads/feature-x" {
		t.Errorf("sha/tree/ref: %+v", run)
	}
	if run.Repo.CommonDir != common || run.Repo.MainDir != dir || run.Repo.Name != filepath.Base(dir) {
		t.Errorf("repo: %+v", run.Repo)
	}
	if len(run.Repo.GitHub) != 1 || run.Repo.GitHub[0] != (api.GitHubRemote{Remote: "origin", Owner: "acme", Name: "alpha"}) {
		t.Errorf("github remotes: %+v", run.Repo.GitHub)
	}
	if run.Class != api.ClassHeld || !run.DefaultBranch || len(run.Ranges) != 1 || len(run.Remotes) != 2 {
		t.Errorf("fields from the request were lost: %+v", run)
	}
	if run.Source.Kind != api.SourceLocalRepo || run.Source.Path != common || run.Source.Sha != sha {
		t.Errorf("source: %+v", run.Source)
	}
}

func refusal(t *testing.T, err error) *api.Refusal {
	t.Helper()
	var r *api.Refusal
	if !errors.As(err, &r) {
		t.Fatalf("want a refusal, got %v", err)
	}
	return r
}

func TestResolveRefusesARepoThatIsNotRegistered(t *testing.T) {
	dir, _, sha := newRepo(t)
	_, err := Git{}.Resolve(context.Background(), api.SubmitRequest{RepoPath: dir, Sha: sha, Ref: "refs/heads/x"})
	if r := refusal(t, err); !strings.Contains(r.Reason, "idem hub add") {
		t.Errorf("reason %q should tell the owner what to run", r.Reason)
	}
}

func TestResolveSkipsTheRegistrationCheckWhenAsked(t *testing.T) {
	dir, _, sha := newRepo(t)
	g := Git{AllowUnregistered: true}
	if _, err := g.Resolve(context.Background(), api.SubmitRequest{RepoPath: dir, Sha: sha, Ref: "refs/heads/x"}); err != nil {
		t.Fatal(err)
	}
}

// A global idem.hub=true must not register every repo: only the repo's own config counts (plan 9).
func TestResolveReadsOnlyTheRepoConfig(t *testing.T) {
	dir, _, sha := newRepo(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[idem]\n\thub = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	_, err := Git{}.Resolve(context.Background(), api.SubmitRequest{RepoPath: dir, Sha: sha, Ref: "refs/heads/x"})
	refusal(t, err)
}

func TestResolveRefusesAMissingShaAndANonRepo(t *testing.T) {
	dir, _, _ := newRepo(t)
	git(t, dir, "config", "idem.hub", "true")
	_, err := Git{}.Resolve(context.Background(), api.SubmitRequest{RepoPath: dir, Sha: strings.Repeat("a", 40), Ref: "refs/heads/x"})
	refusal(t, err)
	_, err = Git{}.Resolve(context.Background(), api.SubmitRequest{RepoPath: t.TempDir(), Sha: strings.Repeat("a", 40), Ref: "refs/heads/x"})
	refusal(t, err)
}

func TestCommonDir(t *testing.T) {
	dir, common, _ := newRepo(t)
	got, err := Git{}.CommonDir(context.Background(), dir)
	if err != nil || got != common {
		t.Fatalf("got %q, %v; want %q", got, err, common)
	}
}
