package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/record"
)

// End-to-end hook tests with the real binary and real git (ported from beta's hooks.test.ts). The remote is a
// local bare repository that git reaches through url.insteadOf, while its configured URL is a github.com one,
// and GitHub is an httptest server (IDEM_GITHUB_API).

var idemBin string

var fakeDigest = "sha256:" + strings.Repeat("d", 64)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "idem-bin-")
	if err != nil {
		panic(err)
	}
	idemBin = filepath.Join(dir, "idem")
	if out, err := exec.Command("go", "build", "-o", idemBin, "../../cmd/idem").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type fakeGitHub struct {
	mu    sync.Mutex
	posts []map[string]string
	srv   *httptest.Server
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/statuses/"):
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			body["path"] = r.URL.Path
			f.mu.Lock()
			f.posts = append(f.posts, body)
			f.mu.Unlock()
			w.WriteHeader(201)
			w.Write([]byte(`{}`))
		case strings.Contains(r.URL.Path, "/actions/runs"):
			w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
		default:
			w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

type env struct {
	t      *testing.T
	work   string
	remote string
	vars   []string
}

func (e *env) git(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", e.work}, args...)...)
	cmd.Env = append(os.Environ(), e.vars...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (e *env) mustGit(args ...string) string {
	e.t.Helper()
	out, err := e.git(args...)
	if err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func (e *env) commit(name string) string {
	os.WriteFile(filepath.Join(e.work, name), []byte(name+"\n"), 0o644)
	e.mustGit("add", name)
	e.mustGit("commit", "-q", "-m", name)
	return e.mustGit("rev-parse", "HEAD")
}

func setupEnv(t *testing.T, gh *fakeGitHub, withIdem bool) *env {
	t.Helper()
	tmp := t.TempDir()
	e := &env{t: t, work: filepath.Join(tmp, "work"), remote: filepath.Join(tmp, "remote.git")}
	// PATH without any idem the machine has installed (Homebrew's, say), plus the test build when wanted.
	var dirs []string
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if _, err := os.Stat(filepath.Join(d, "idem")); err != nil {
			dirs = append(dirs, d)
		}
	}
	path := strings.Join(dirs, string(os.PathListSeparator))
	if withIdem {
		path = filepath.Dir(idemBin) + ":" + path
	}
	e.vars = []string{"PATH=" + path, "GH_TOKEN=test-token", "XDG_STATE_HOME=" + filepath.Join(tmp, "state"),
		// No hub here, and never the real one: `idem run --native` and `idem lock` look for a hub socket in this directory.
		"IDEM_STATE_DIR=" + filepath.Join(tmp, "hub"),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	if gh != nil {
		e.vars = append(e.vars, "IDEM_GITHUB_API="+gh.srv.URL)
	}
	if out, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", e.remote).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	os.MkdirAll(e.work, 0o755)
	e.mustGit("init", "-q", "-b", "main")
	e.mustGit("config", "user.email", "t@example.com")
	e.mustGit("config", "user.name", "t")
	e.mustGit("config", "commit.gpgsign", "false")
	e.mustGit("remote", "add", "origin", "https://github.com/o/r.git")
	e.mustGit("config", "url."+e.remote+".insteadOf", "https://github.com/o/r.git")
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte("version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: "+fakeDigest+"\n  platforms: {linux/arm64: "+fakeDigest+"}\njobs: {a: {steps: [{run: 'true'}]}}\n"), 0o644)
	e.mustGit("add", ".idem.yml")
	e.mustGit("commit", "-q", "-m", "first")
	// Install the hooks with the real command.
	cmd := exec.Command(idemBin, "hooks", "install")
	cmd.Dir, cmd.Env = e.work, append(os.Environ(), e.vars...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hooks install: %v %s", err, out)
	}
	e.mustGit("add", ".githooks")
	e.mustGit("commit", "-q", "-m", "hooks")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	return e
}

func (e *env) store() record.Store {
	common := e.mustGit("rev-parse", "--path-format=absolute", "--git-common-dir")
	return record.Store{Dir: filepath.Join(common, "idem")}
}

// recordPass writes what a green full container run writes, so reference-transaction has something to post.
func (e *env) recordPass(sha string) {
	tree := e.mustGit("rev-parse", sha+"^{tree}")
	s := e.store()
	now := time.Now().UTC()
	if err := s.WritePass(record.Pass{Sha: sha, Tree: tree, Image: record.ImageRef{Platform: "linux/arm64", Digest: fakeDigest}, Idem: "0.0.0-dev", StartedAt: now, DurationMs: 9000}); err != nil {
		e.t.Fatal(err)
	}
	if err := s.WriteRun(record.Run{ID: record.NewRunID(now), Sha: sha, Mode: record.ModeContainer, OK: true, At: now,
		Tree: tree, Platform: "linux/arm64", Digest: fakeDigest, Idem: "0.0.0-dev"}); err != nil {
		e.t.Fatal(err)
	}
}

func TestReferenceTransactionPostsOnceForARecordedPush(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	sha := e.commit("with-record")
	e.recordPass(sha)
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	if gh.count() != 1 {
		t.Fatalf("%d posts, want 1", gh.count())
	}
	p := gh.posts[0]
	if p["state"] != "success" || p["context"] != "idem" || !strings.HasSuffix(p["path"], "/repos/o/r/statuses/"+sha) ||
		!strings.HasPrefix(p["description"], "idem/1 tree=") {
		t.Errorf("post %v", p)
	}
	e.mustGit("fetch", "-q", "origin")
	if gh.count() != 1 {
		t.Errorf("a later fetch posted again (%d posts)", gh.count())
	}
}

// The hub posts a held run's status when the push lands, as the hook does. The hook may find the sha unposted, then
// wait for the posting lock while the hub posts and marks it. It must look again once it holds the lock, or GitHub gets
// the same success twice.
func TestReferenceTransactionLeavesAShaPostedWhileItWaitedForTheLock(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	sha := e.commit("raced")
	e.recordPass(sha)
	st := e.store()
	locked, release := make(chan struct{}), make(chan struct{})
	go st.WithPostLock(sha, func() error { close(locked); <-release; return nil })
	<-locked
	pushed := make(chan struct{})
	go func() {
		defer close(pushed)
		e.git("push", "-q", "--no-verify", "origin", "main")
	}()
	time.Sleep(700 * time.Millisecond) // the hook is now waiting for the lock
	if err := st.MarkPosted("o", "r", sha, time.Now()); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-pushed
	if gh.count() != 0 {
		t.Errorf("the hook posted again after another poster had posted and marked the sha: %v", gh.posts)
	}
}

func TestReferenceTransactionQuietWithoutARecord(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	e.commit("no-record")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	if gh.count() != 0 {
		t.Errorf("%d posts for a commit without a record", gh.count())
	}
}

func TestLaterFailedRunBlocksThePost(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	sha := e.commit("then-failed")
	e.recordPass(sha)
	time.Sleep(1100 * time.Millisecond) // run ids sort by second
	later := time.Now().UTC()
	e.store().WriteRun(record.Run{ID: record.NewRunID(later), Sha: sha, Mode: record.ModeContainer, OK: false, At: later, Failed: []string{"audit"}})
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	if gh.count() != 0 {
		t.Errorf("posted success although the latest full run failed")
	}
}

func TestGitKeepsWorkingWithoutIdem(t *testing.T) {
	e := setupEnv(t, nil, false)
	e.commit("no-idem")
	e.mustGit("checkout", "-q", "-b", "side")
	e.mustGit("checkout", "-q", "main")
	e.mustGit("fetch", "-q", "origin")
	e.mustGit("tag", "v1")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	out, err := e.git("push", "origin", "main")
	if err == nil || !strings.Contains(out, "brew install koficodedat/tap/idem") {
		t.Fatalf("push without idem: err %v, output %q", err, out)
	}
}

func TestPrePushRefusesANonHeadBranch(t *testing.T) {
	e := setupEnv(t, newFakeGitHub(t), true)
	e.mustGit("branch", "other")
	e.commit("ahead")
	e.mustGit("checkout", "-q", "other")
	e.commit("other-change")
	e.mustGit("checkout", "-q", "main")
	out, err := e.git("push", "origin", "other")
	if err == nil || !strings.Contains(out, "is not HEAD") {
		t.Fatalf("err %v, output %q", err, out)
	}
}

func TestTagsAndDeletionsSkipTheGate(t *testing.T) {
	e := setupEnv(t, newFakeGitHub(t), true)
	e.mustGit("tag", "v1")
	e.mustGit("push", "-q", "origin", "v1") // no Docker needed: tags are not gated
	e.mustGit("push", "-q", "--no-verify", "origin", "main:gone")
	e.mustGit("push", "-q", "origin", ":gone")
}

func TestHooksIgnoreAnInheritedGitDir(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	other := setupEnv(t, nil, true)
	sha := e.commit("inherited")
	e.recordPass(sha)
	otherGit := other.mustGit("rev-parse", "--path-format=absolute", "--git-dir")
	// Push from e while the environment points git's hooks at another repository: the hook must still act on
	// e (the checkout it runs in), not on other.
	cmd := exec.Command("git", "--git-dir="+filepath.Join(e.work, ".git"), "--work-tree="+e.work, "push", "-q", "--no-verify", "origin", "main")
	cmd.Dir = e.work
	cmd.Env = append(append(os.Environ(), e.vars...), "GIT_DIR="+otherGit, "GIT_WORK_TREE="+other.work)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if gh.count() != 1 || !strings.HasSuffix(gh.posts[0]["path"], sha) {
		t.Errorf("posts %v: the hook didn't act on the pushing checkout", gh.posts)
	}
	if _, err := os.Stat(filepath.Join(otherGit, "idem", "posted")); err == nil {
		t.Error("records written to the other repository")
	}
}

func TestSecondGitHubRemoteGetsItsOwnStatus(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	fork := filepath.Join(t.TempDir(), "fork.git")
	exec.Command("git", "init", "-q", "--bare", "-b", "main", fork).Run()
	e.mustGit("remote", "add", "fork", "https://github.com/me/r.git")
	e.mustGit("config", "url."+fork+".insteadOf", "https://github.com/me/r.git")
	sha := e.commit("two-remotes")
	e.recordPass(sha)
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	e.mustGit("push", "-q", "--no-verify", "fork", "main")
	if gh.count() != 2 || !strings.Contains(gh.posts[0]["path"], "/repos/o/r/") || !strings.Contains(gh.posts[1]["path"], "/repos/me/r/") {
		t.Fatalf("posts %v", gh.posts)
	}
}

func TestFetchDoesNotStartIdemWithoutRuns(t *testing.T) {
	e := setupEnv(t, newFakeGitHub(t), true)
	// Replace idem on PATH with a stub that leaves a trace if the hook starts it.
	stubDir := t.TempDir()
	trace := filepath.Join(stubDir, "started")
	os.WriteFile(filepath.Join(stubDir, "idem"), []byte("#!/bin/sh\ntouch "+trace+"\n"), 0o755)
	e.vars = append(e.vars, "PATH="+stubDir+":"+os.Getenv("PATH"))
	clone := t.TempDir()
	exec.Command("git", "clone", "-q", e.remote, clone).Run()
	for i := range 5 {
		os.WriteFile(filepath.Join(clone, "f"), []byte{byte('a' + i)}, 0o644)
		exec.Command("git", "-C", clone, "-c", "user.email=t@x", "-c", "user.name=t", "commit", "-qam", "x", "--allow-empty").Run()
		exec.Command("git", "-C", clone, "push", "-q", "origin", "HEAD:refs/heads/b"+string(rune('0'+i))).Run()
	}
	e.mustGit("fetch", "-q", "origin")
	if _, err := os.Stat(trace); err == nil {
		t.Error("the reference-transaction hook started idem for refs with no runs")
	}
}

func TestAttestNeedsTheRunsOwnPass(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	sha := e.commit("mismatch")
	tree := e.mustGit("rev-parse", sha+"^{tree}")
	s := e.store()
	now := time.Now().UTC()
	s.WritePass(record.Pass{Sha: sha, Tree: tree, Image: record.ImageRef{Platform: "linux/arm64", Digest: fakeDigest}, Idem: "0.0.0-dev", StartedAt: now})
	// The latest run vouches for a different pass (another digest): no success may be posted.
	s.WriteRun(record.Run{ID: record.NewRunID(now), Sha: sha, Mode: record.ModeContainer, OK: true, At: now,
		Tree: tree, Platform: "linux/amd64", Digest: "sha256:" + strings.Repeat("e", 64)})
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	if gh.count() != 0 {
		t.Errorf("posted %v for a run that doesn't vouch for the stored pass", gh.posts)
	}
}

func TestHooksInstallKeepsCustomHooks(t *testing.T) {
	e := setupEnv(t, nil, true)
	os.WriteFile(filepath.Join(e.work, ".githooks", "pre-push"), []byte("#!/bin/sh\nmy-own-checks\n"), 0o755)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(idemBin, append([]string{"hooks", "install"}, args...)...)
		cmd.Dir, cmd.Env = e.work, append(os.Environ(), e.vars...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run(); err == nil || !strings.Contains(out, "didn't write") {
		t.Fatalf("custom hook replaced: %v %s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(e.work, ".githooks", "pre-push")); !strings.Contains(string(b), "my-own-checks") {
		t.Fatal("custom hook changed")
	}
	if out, err := run("--dir", "/tmp/elsewhere"); err == nil || !strings.Contains(out, "relative") {
		t.Errorf("absolute --dir: %v %s", err, out)
	}
	if out, err := run("--force"); err != nil {
		t.Errorf("--force: %v %s", err, out)
	}
}

func TestGitHubAPIOverrideMustBeHTTPS(t *testing.T) {
	t.Setenv("GH_TOKEN", "x")
	for url, ok := range map[string]bool{"https://ghe.example/api/v3": true, "http://127.0.0.1:9": true, "http://localhost:9": true, "http://ghe.example/api/v3": false} {
		t.Setenv("IDEM_GITHUB_API", url)
		_, err := (&App{}).github(context.Background())
		if (err == nil) != ok {
			t.Errorf("%s: err %v", url, err)
		}
	}
}
