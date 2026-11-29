package app

import (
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

// End-to-end hook tests with the real binary and real git (ported from duly's hooks.test.ts). The remote is a
// local bare repository that git reaches through url.insteadOf, while its configured URL is a github.com one,
// and GitHub is an httptest server (IDEM_GITHUB_API).

var idemBin string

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
	path := os.Getenv("PATH")
	if withIdem {
		path = filepath.Dir(idemBin) + ":" + path
	}
	e.vars = []string{"PATH=" + path, "GH_TOKEN=test-token", "XDG_STATE_HOME=" + filepath.Join(tmp, "state"),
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
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {steps: [{run: 'true'}]}}\n"), 0o644)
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
	if err := s.WritePass(record.Pass{Sha: sha, Tree: tree, Image: record.ImageRef{Platform: "linux/arm64", Digest: "sha256:x"}, Idem: "0.0.0-dev", StartedAt: now, DurationMs: 9000}); err != nil {
		e.t.Fatal(err)
	}
	if err := s.WriteRun(record.Run{ID: record.NewRunID(now), Sha: sha, Mode: record.ModeContainer, OK: true, At: now}); err != nil {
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
	cmd := exec.Command("git", "-C", e.work, "push", "-q", "--no-verify", "origin", "main")
	cmd.Env = append(append(os.Environ(), e.vars...), "GIT_DIR="+filepath.Join(e.work, ".git"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	_ = otherGit
	if gh.count() != 1 {
		t.Errorf("%d posts", gh.count())
	}
	if _, err := os.Stat(filepath.Join(otherGit, "idem")); err == nil {
		t.Error("records written to another repository")
	}
}
