package gh

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/status"
)

var (
	sha   = strings.Repeat("c", 40)
	tree  = strings.Repeat("a", 40)
	other = strings.Repeat("b", 40)
	t0    = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
)

// fakeGitHub is a commit-status API: it lists the statuses it is given (newest first, 100 a page), records each status
// posted to it, and answers the workflow-run calls of a repair.
type fakeGitHub struct {
	mu       sync.Mutex
	login    string
	existing []github.Status
	posted   []map[string]string
	auth     []string // the Authorization header of every request
	users    int
	// answers: the status of the next POSTs (the last one repeats); 0 or empty means 201.
	postStatus []int
	// listStatus, when not 0, is the status of every statuses listing.
	listStatus int
	runs       []github.Run
	runsGate   chan struct{} // when set, a run listing waits for it to close
	reruns     []string
	srv        *httptest.Server

	// Pull requests and comments (comment_test.go).
	pulls         []map[string]any         // what the pulls of a commit are
	comments      map[int][]map[string]any // the comments of each pull request
	made          []map[string]string      // every comment created: its body and the pull request's number
	edited        map[int64]string         // the new text of each comment that was patched
	pullsStatus   int                      // when not 0, the status of the pulls listing
	commentStatus int                      // when not 0, the status of a comment create or patch
	lookups       int                      // calls that looked for pull requests or comments
	pullTries     int                      // listings of a commit's pull requests, failed ones included
	commentTries  int                      // attempts to create a comment, failed ones included
	onCommentTry  func(n int)              // called with the attempt's number before a comment create is answered (the lock is held)
	pullsBody     string                   // when set, what the pulls listing answers instead of JSON of pulls
}

func newGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{login: "owner-login"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	gate := f.runsGate
	f.mu.Unlock()
	switch {
	case r.URL.Path == "/user":
		f.mu.Lock()
		f.users++
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]string{"login": f.login})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/statuses") && strings.Contains(r.URL.Path, "/commits/"):
		f.listStatuses(w, r)
	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/statuses/"):
		f.acceptStatus(w, r)
	case r.URL.Path == "/repos/o/r/actions/runs":
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"total_count": len(f.runs), "workflow_runs": f.runs})
	case strings.HasSuffix(r.URL.Path, "/rerun-failed-jobs"):
		f.mu.Lock()
		f.reruns = append(f.reruns, r.URL.Path)
		f.mu.Unlock()
		w.WriteHeader(201)
	case strings.Contains(r.URL.Path, "/pulls") || strings.Contains(r.URL.Path, "/comments"):
		f.serveComments(w, r)
	default:
		w.WriteHeader(404)
	}
}

func (f *fakeGitHub) listStatuses(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listStatus != 0 {
		w.WriteHeader(f.listStatus)
		w.Write([]byte(`{"message":"No commit found for SHA: ` + sha + `"}`))
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	lo, hi := min((page-1)*100, len(f.existing)), min(page*100, len(f.existing))
	json.NewEncoder(w).Encode(f.existing[lo:hi])
}

func (f *fakeGitHub) acceptStatus(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	code := 201
	if len(f.postStatus) > 0 {
		code = f.postStatus[0]
		if len(f.postStatus) > 1 {
			f.postStatus = f.postStatus[1:]
		}
	}
	if code/100 != 2 {
		w.WriteHeader(code)
		w.Write([]byte(`{"message":"refused"}`))
		return
	}
	body["path"] = r.URL.Path
	f.posted = append(f.posted, body)
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"id": 100 + len(f.posted)})
}

func (f *fakeGitHub) posts() []map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]string(nil), f.posted...)
}

// st builds an `idem` status; n orders them (a higher n is newer).
func st(n int, state, desc, login string) github.Status {
	s := github.Status{ID: int64(n), Context: status.Context, State: state, Description: desc, CreatedAt: t0.Add(time.Duration(n) * time.Minute)}
	s.Creator = &struct {
		Login string `json:"login"`
	}{login}
	return s
}

func passLine(tr string) string {
	return status.Format(status.Attestation{OK: true, Tree: tr, Platform: "linux/arm64", Version: "0.5.0", Seconds: 90})
}

// poster is a Poster against the fake, with a token that changes on every read.
func newPoster(t *testing.T, f *fakeGitHub, mod ...func(*Options)) (*Poster, *int) {
	t.Helper()
	reads := 0
	o := Options{BaseURL: f.srv.URL, StateDir: t.TempDir(), Token: func(context.Context) (string, error) {
		reads++
		return "token-" + strconv.Itoa(reads), nil
	}}
	for _, m := range mod {
		m(&o)
	}
	p := New(o)
	t.Cleanup(p.Close)
	return p, &reads
}

func entry(kind api.PostKind, state api.PostState, text string) api.OutboxEntry {
	return api.OutboxEntry{ID: "r-1-" + string(kind) + "-o_r", RunID: "r-1", Kind: kind, Sha: sha, Tree: tree, Owner: "o", Repo: "r", State: state, Text: text}
}

func deliver(t *testing.T, p *Poster, e api.OutboxEntry) {
	t.Helper()
	code, err := p.Post(context.Background(), e)
	if err != nil || code/100 != 2 {
		t.Fatalf("not delivered: %d %v", code, err)
	}
}

func TestAPendingStatusIsPostedWithTheTreeInItsDescription(t *testing.T) {
	f := newGitHub(t)
	p, _ := newPoster(t, f)
	deliver(t, p, entry(api.PostQueued, api.PostPending, "queued"))
	got := f.posts()
	if len(got) != 1 || got[0]["state"] != "pending" || got[0]["context"] != "idem" || got[0]["description"] != "idem/1 tree="+tree+" queued" ||
		!strings.HasSuffix(got[0]["path"], "/repos/o/r/statuses/"+sha) {
		t.Fatalf("posted %v", got)
	}
}

func TestEachFinalStateIsPosted(t *testing.T) {
	for _, c := range []struct {
		state api.PostState
		text  string
	}{
		{api.PostSuccess, "img=linux/arm64 v=0.5.0 93s"},
		{api.PostFailure, "failed: e2e,audit"},
		{api.PostError, "not tested: e2e too slow (8m0s timeout)"},
	} {
		f := newGitHub(t)
		p, _ := newPoster(t, f)
		deliver(t, p, entry(api.PostFinal, c.state, c.text))
		if got := f.posts(); len(got) != 1 || got[0]["state"] != string(c.state) || got[0]["description"] != "idem/1 tree="+tree+" "+c.text {
			t.Errorf("%s: posted %v", c.state, got)
		}
	}
}

func TestADescriptionIsCutTo140Characters(t *testing.T) {
	f := newGitHub(t)
	p, _ := newPoster(t, f)
	deliver(t, p, entry(api.PostFinal, api.PostError, "not tested: "+strings.Repeat("word ", 60)))
	d := f.posts()[0]["description"]
	if n := len([]rune(d)); n != 140 || !strings.HasSuffix(d, "…") {
		t.Errorf("%d characters: %q", n, d)
	}
}

// The token is read for every post and sent as that post's own credential; the poster keeps none.
func TestTheTokenIsReadForEveryPost(t *testing.T) {
	f := newGitHub(t)
	p, reads := newPoster(t, f)
	deliver(t, p, entry(api.PostQueued, api.PostPending, "queued"))
	deliver(t, p, entry(api.PostRunning, api.PostPending, "running"))
	if *reads != 2 {
		t.Errorf("the token was read %d times for 2 posts", *reads)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !contains(f.auth, "Bearer token-1") || !contains(f.auth, "Bearer token-2") || contains(f.auth, "Bearer token-3") {
		t.Errorf("Authorization headers %v", f.auth)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// A missing token is a reason to try again later, never a crash, and nothing is sent without one.
func TestAMissingTokenIsRetryable(t *testing.T) {
	f := newGitHub(t)
	p, _ := newPoster(t, f, func(o *Options) {
		o.Token = func(context.Context) (string, error) {
			return "", errors.New("no GitHub token: set GH_TOKEN or run `gh auth login`")
		}
	})
	code, err := p.Post(context.Background(), entry(api.PostFinal, api.PostSuccess, "img=x"))
	if err == nil || code != 0 || !strings.Contains(err.Error(), "gh auth login") {
		t.Errorf("got %d, %v", code, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.auth) != 0 {
		t.Errorf("requests were sent without a token: %v", f.auth)
	}
}

// The default token source is GH_TOKEN, else `gh auth token`: with neither, the answer is the same error.
func TestTheDefaultTokenSourceFailsCleanlyWithoutGh(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("PATH", t.TempDir())
	f := newGitHub(t)
	p := New(Options{BaseURL: f.srv.URL, StateDir: t.TempDir()})
	t.Cleanup(p.Close)
	if code, err := p.Post(context.Background(), entry(api.PostQueued, api.PostPending, "queued")); err == nil || code != 0 {
		t.Errorf("got %d, %v", code, err)
	}
}

// The same entry may arrive twice after a crash: the repeat posts nothing and still counts as delivered.
func TestARepeatedEntryIsDeliveredWithoutAPost(t *testing.T) {
	f := newGitHub(t)
	p, _ := newPoster(t, f)
	e := entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s")
	deliver(t, p, e)
	f.mu.Lock()
	f.existing = []github.Status{st(1, "success", "idem/1 tree="+tree+" "+e.Text, "owner-login")}
	f.mu.Unlock()
	deliver(t, p, e)
	if n := len(f.posts()); n != 1 {
		t.Errorf("%d posts, want 1", n)
	}
}

// GitHub logins are case-insensitive: a status the token's own account posted, in another case, counts as ours.
func TestTrustedLoginsAreComparedWithoutCase(t *testing.T) {
	f := newGitHub(t)
	f.login = "Owner-Login"
	e := entry(api.PostQueued, api.PostPending, "queued")
	f.existing = []github.Status{st(1, "pending", "idem/1 tree="+tree+" queued", "owner-login")}
	p, _ := newPoster(t, f)
	deliver(t, p, e)
	if n := len(f.posts()); n != 0 {
		t.Errorf("a repeat of our own status was posted again: %v", f.posts())
	}
	// A login in the trusted list counts too, in any case.
	f.mu.Lock()
	f.login = "someone-else"
	f.mu.Unlock()
	p2, _ := newPoster(t, f, func(o *Options) { o.Trusted = []string{"OWNER-LOGIN"} })
	deliver(t, p2, e)
	if n := len(f.posts()); n != 0 {
		t.Errorf("a repeat of a trusted account's status was posted again: %v", f.posts())
	}
}

// Another account posted since: the repeat goes out and puts our result back.
func TestAStatusFromAnotherAccountDoesNotCountAsOurs(t *testing.T) {
	f := newGitHub(t)
	f.existing = []github.Status{st(1, "pending", "idem/1 tree="+tree+" queued", "stranger")}
	p, _ := newPoster(t, f)
	deliver(t, p, entry(api.PostQueued, api.PostPending, "queued"))
	if n := len(f.posts()); n != 1 {
		t.Errorf("%d posts, want 1", n)
	}
}

// Plan 17.3: a pending or an error never goes over a trusted success for the same tree; the entry is delivered all the same.
func TestAPendingOrErrorNeverReplacesTheSameTreesSuccess(t *testing.T) {
	for _, e := range []api.OutboxEntry{
		entry(api.PostQueued, api.PostPending, "queued"),
		entry(api.PostFinal, api.PostError, "cancelled: by the owner"),
	} {
		f := newGitHub(t)
		f.existing = []github.Status{st(1, "success", passLine(tree), "owner-login")}
		p, _ := newPoster(t, f)
		deliver(t, p, e)
		if n := len(f.posts()); n != 0 {
			t.Errorf("%s over a success: %v", e.State, f.posts())
		}
	}
	// A failure may replace it; a pending may go over a success for another tree.
	f := newGitHub(t)
	f.existing = []github.Status{st(1, "success", passLine(tree), "owner-login")}
	p, _ := newPoster(t, f)
	deliver(t, p, entry(api.PostFinal, api.PostFailure, "failed: e2e"))
	f.mu.Lock()
	f.existing = []github.Status{st(1, "success", passLine(other), "owner-login")}
	f.mu.Unlock()
	deliver(t, p, entry(api.PostQueued, api.PostPending, "queued"))
	if n := len(f.posts()); n != 2 {
		t.Errorf("%d posts, want 2: %v", n, f.posts())
	}
}

// 1,000 statuses per commit is GitHub's limit: past 900 only a final status goes out, and a skipped pending is delivered.
func TestPendingStopsAt900ButTheFinalStatusStillGoesOut(t *testing.T) {
	f := newGitHub(t)
	for i := range 900 {
		f.existing = append([]github.Status{st(i+1, "pending", "idem/1 tree="+other+" running "+strconv.Itoa(i), "owner-login")}, f.existing...)
	}
	p, _ := newPoster(t, f)
	deliver(t, p, entry(api.PostRunning, api.PostPending, "running"))
	if n := len(f.posts()); n != 0 {
		t.Fatalf("a pending was posted at the cap: %v", f.posts())
	}
	deliver(t, p, entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s"))
	if got := f.posts(); len(got) != 1 || got[0]["state"] != "success" {
		t.Errorf("posts %v", got)
	}
}

// A commit GitHub does not have yet (the push has not landed) is a 422: try again later.
func TestAnUnknownShaIsRetried(t *testing.T) {
	f := newGitHub(t)
	f.listStatus = 422
	p, _ := newPoster(t, f)
	code, err := p.Post(context.Background(), entry(api.PostQueued, api.PostPending, "queued"))
	if code != 422 || err == nil {
		t.Errorf("got %d, %v: want 422 and an error", code, err)
	}
	// The post itself refused with 422 (the listing found the commit): the same.
	f2 := newGitHub(t)
	f2.postStatus = []int{422}
	p2, _ := newPoster(t, f2)
	if code, err := p2.Post(context.Background(), entry(api.PostQueued, api.PostPending, "queued")); code != 422 || err == nil {
		t.Errorf("got %d, %v", code, err)
	}
}

func TestAServerErrorIsRetried(t *testing.T) {
	f := newGitHub(t)
	f.postStatus = []int{502}
	p, _ := newPoster(t, f)
	if code, err := p.Post(context.Background(), entry(api.PostQueued, api.PostPending, "queued")); code != 502 || err == nil {
		t.Errorf("got %d, %v", code, err)
	}
	if n := len(f.posts()); n != 0 {
		t.Errorf("%d posts after a 502", n)
	}
}

func TestATransportErrorIsRetriedWithStatusZero(t *testing.T) {
	f := newGitHub(t)
	f.srv.Close()
	p, _ := newPoster(t, f)
	if code, err := p.Post(context.Background(), entry(api.PostQueued, api.PostPending, "queued")); code != 0 || err == nil {
		t.Errorf("got %d, %v", code, err)
	}
}

// No client-side retry loop: the outbox owns the backoff, and a hub that waits in a loop would hold its flush.
func TestOneAttemptPerPost(t *testing.T) {
	f := newGitHub(t)
	f.postStatus = []int{500}
	p, _ := newPoster(t, f)
	start := time.Now()
	p.Post(context.Background(), entry(api.PostQueued, api.PostPending, "queued"))
	f.mu.Lock()
	n := len(f.auth)
	f.mu.Unlock()
	if n > 3 || time.Since(start) > 900*time.Millisecond { // /user, listing, one post
		t.Errorf("%d requests in %v: the client retried", n, time.Since(start))
	}
}

// The token never appears in an error the outbox stores.
func TestErrorsNeverCarryTheToken(t *testing.T) {
	f := newGitHub(t)
	f.postStatus = []int{500}
	p, _ := newPoster(t, f)
	_, err := p.Post(context.Background(), entry(api.PostQueued, api.PostPending, "queued"))
	if err == nil || strings.Contains(err.Error(), "token-") {
		t.Errorf("err %v", err)
	}
}

// --- the rerun after a pass ---

// repoWithVerify makes a repository whose commit has a workflow that uses the verify action, and returns its git dir
// and commit.
func repoWithVerify(t *testing.T) (common, head string) {
	t.Helper()
	dir := t.TempDir()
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
	if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("uses: koficodedat/idem/verify@v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g("add", "-A")
	g("commit", "-q", "-m", "x")
	return g("rev-parse", "--path-format=absolute", "--git-common-dir"), g("rev-parse", "HEAD")
}

func failedVerify() github.Run {
	return github.Run{ID: 5, Path: ".github/workflows/ci.yml", Event: "pull_request", Status: "completed", Conclusion: "failure"}
}

// After the pass is posted, the verify run that failed on the pending status is rerun. It happens in its own goroutine:
// Post returns while the run listing is still stuck.
func TestAPassReRunsTheFailedVerifyRunWithoutHoldingThePost(t *testing.T) {
	common, head := repoWithVerify(t)
	f := newGitHub(t)
	f.runs = []github.Run{failedVerify()}
	f.runsGate = make(chan struct{})
	p, _ := newPoster(t, f, func(o *Options) { o.RepoDir = func(string) string { return common } })
	e := entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s")
	e.Sha = head
	f.mu.Lock()
	f.existing = nil
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { defer close(done); deliver(t, p, e) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Post waited for the verify run")
	}
	close(f.runsGate)
	p.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reruns) != 1 || !strings.Contains(f.reruns[0], "/runs/5/") {
		t.Errorf("reruns %v", f.reruns)
	}
}

// Only a delivered pass asks for a rerun; a pending, a failure and an error do not, and neither does a run whose
// repository the poster cannot find.
func TestOnlyAFinalSuccessRepairsCI(t *testing.T) {
	common, head := repoWithVerify(t)
	for name, e := range map[string]api.OutboxEntry{
		"pending": entry(api.PostRunning, api.PostPending, "running"),
		"failure": entry(api.PostFinal, api.PostFailure, "failed: e2e"),
		"error":   entry(api.PostFinal, api.PostError, "not tested: x"),
	} {
		f := newGitHub(t)
		f.runs = []github.Run{failedVerify()}
		p, _ := newPoster(t, f, func(o *Options) { o.RepoDir = func(string) string { return common } })
		e.Sha = head
		deliver(t, p, e)
		p.Wait()
		if len(f.reruns) != 0 {
			t.Errorf("%s: reran %v", name, f.reruns)
		}
	}
	f := newGitHub(t)
	f.runs = []github.Run{failedVerify()}
	p, _ := newPoster(t, f) // no RepoDir: the poster cannot read the repository's workflow
	e := entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s")
	e.Sha = head
	deliver(t, p, e)
	p.Wait()
	if len(f.reruns) != 0 {
		t.Errorf("reran without a repository: %v", f.reruns)
	}
}

// A repair that finds nothing to do, or cannot read the runs, never turns a delivered post into a failure.
func TestARepairThatFailsDoesNotFailThePost(t *testing.T) {
	f := newGitHub(t)
	f.runs = nil
	p, _ := newPoster(t, f, func(o *Options) { o.RepoDir = func(string) string { return filepath.Join(t.TempDir(), "missing") } })
	deliver(t, p, entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s"))
	p.Wait()
}
