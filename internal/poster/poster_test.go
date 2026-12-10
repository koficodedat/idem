package poster

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/status"
)

var (
	sha   = strings.Repeat("c", 40)
	tree  = strings.Repeat("a", 40)
	other = strings.Repeat("b", 40)
	t0    = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
)

func pass(tr string) string {
	return status.Format(status.Attestation{OK: true, Tree: tr, Platform: "linux/arm64", Version: "0.5.0", Seconds: 90})
}

func fail(tr string) string {
	return status.Format(status.Attestation{Tree: tr, Failed: []string{"audit"}})
}

// fakeHub is a GitHub that lists the statuses it is given (newest first, 100 a page, like the real one) and records
// each status posted to it.
type fakeHub struct {
	mu       sync.Mutex
	existing []github.Status
	posted   []map[string]string
	failPost bool
	nextID   int64
}

func newClient(t *testing.T, existing ...github.Status) (*github.Client, *fakeHub) {
	t.Helper()
	f := &fakeHub{existing: existing, nextID: 1000}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/commits/"+sha+"/statuses":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			lo := min((page-1)*100, len(f.existing))
			hi := min(page*100, len(f.existing))
			json.NewEncoder(w).Encode(f.existing[lo:hi])
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/statuses/"+sha:
			if f.failPost {
				w.WriteHeader(422)
				w.Write([]byte(`{"message":"too many statuses"}`))
				return
			}
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			f.posted = append(f.posted, body)
			f.nextID++
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"id": f.nextID})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return &github.Client{Token: "t", BaseURL: srv.URL}, f
}

// st builds a status; n orders them (a higher n is newer).
func st(n int, state, desc, login string) github.Status {
	s := github.Status{ID: int64(n), Context: status.Context, State: state, Description: desc, CreatedAt: t0.Add(time.Duration(n) * time.Minute)}
	s.Creator = &struct {
		Login string `json:"login"`
	}{login}
	return s
}

// newestFirst lists statuses the way GitHub does.
func newestFirst(list ...github.Status) []github.Status {
	out := make([]github.Status, len(list))
	for i, s := range list {
		out[len(list)-1-i] = s
	}
	return out
}

func post(t *testing.T, c *github.Client, state, desc string) Result {
	t.Helper()
	p := Poster{API: c, Login: "alpha"}
	res, err := p.PostIfChanged(context.Background(), Post{Owner: "o", Repo: "r", Sha: sha, State: state, Description: desc})
	if err != nil {
		t.Fatalf("PostIfChanged: %v", err)
	}
	return res
}

func wantPosted(t *testing.T, res Result, f *fakeHub, posts int) {
	t.Helper()
	if !res.Posted || res.Why != "" || len(f.posted) != posts {
		t.Errorf("result %+v, %d posts, want a post (%d in all)", res, len(f.posted), posts)
	}
}

func wantSkipped(t *testing.T, res Result, f *fakeHub, why string) {
	t.Helper()
	if res.Posted || !strings.Contains(res.Why, why) || len(f.posted) != 0 {
		t.Errorf("result %+v, %d posts, want a skip for %q", res, len(f.posted), why)
	}
}

func TestPostsTheFirstStatus(t *testing.T) {
	c, f := newClient(t)
	q := status.FormatQueued(tree, 1, "")
	res := post(t, c, "pending", q)
	wantPosted(t, res, f, 1)
	if res.ID == 0 || f.posted[0]["state"] != "pending" || f.posted[0]["description"] != q || f.posted[0]["context"] != status.Context {
		t.Errorf("posted %v, result %+v", f.posted, res)
	}
}

func TestSendsTheTargetURL(t *testing.T) {
	c, f := newClient(t)
	p := Poster{API: c, Login: "alpha"}
	if _, err := p.PostIfChanged(context.Background(), Post{Owner: "o", Repo: "r", Sha: sha, State: "pending",
		Description: status.FormatQueued(tree, 1, ""), TargetURL: "http://127.0.0.1:1/runs/1"}); err != nil {
		t.Fatal(err)
	}
	if f.posted[0]["target_url"] != "http://127.0.0.1:1/runs/1" {
		t.Errorf("posted %v", f.posted)
	}
}

func TestSkipsWhenNothingChanged(t *testing.T) {
	q := status.FormatQueued(tree, 1, "")
	c, f := newClient(t, st(1, "pending", q, "alpha"))
	wantSkipped(t, post(t, c, "pending", q), f, "unchanged")
}

func TestPostsWhenTheDescriptionOrTheStateChanged(t *testing.T) {
	q := status.FormatQueued(tree, 1, "")
	c, f := newClient(t, st(1, "pending", q, "alpha"))
	wantPosted(t, post(t, c, "pending", status.FormatQueued(tree, 2, "")), f, 1)
	wantPosted(t, post(t, c, "failure", fail(tree)), f, 2)
}

// Only the newest status counts: an older identical one does not stop a post that goes back to it.
func TestComparesWithTheNewestStatusOnly(t *testing.T) {
	q := status.FormatQueued(tree, 1, "")
	r := status.FormatRunning(tree, 1, 2, "", "", "")
	c, f := newClient(t, newestFirst(st(1, "pending", q, "alpha"), st(2, "pending", r, "alpha"))...)
	wantPosted(t, post(t, c, "pending", q), f, 1)
}

// A newer status from another trusted login is what verify reads, so it is what a post is compared with.
func TestComparesWithTheNewestTrustedStatus(t *testing.T) {
	good := pass(tree)
	c, f := newClient(t, newestFirst(st(1, "success", good, "alpha"), st(2, "failure", fail(tree), "beta"))...)
	p := Poster{API: c, Login: "alpha", Trusted: []string{"beta"}}
	res, err := p.PostIfChanged(context.Background(), Post{Owner: "o", Repo: "r", Sha: sha, State: "success", Description: good})
	if err != nil || !res.Posted || len(f.posted) != 1 {
		t.Errorf("result %+v err %v posts %v", res, err, f.posted)
	}
}

func TestLoginsIgnoreCase(t *testing.T) {
	q := status.FormatQueued(tree, 1, "")
	c, f := newClient(t, st(1, "pending", q, "ALPHA"))
	wantSkipped(t, post(t, c, "pending", q), f, "unchanged")
}

// The required check is judged by the newest status in the context from anyone. If another account posted after
// ours, our identical post is not a duplicate: it puts the result back. Statuses of other contexts do not matter.
func TestPostsAgainWhenAnotherAccountPostedLater(t *testing.T) {
	good := pass(tree)
	c, f := newClient(t, newestFirst(st(1, "success", good, "alpha"), st(2, "failure", fail(tree), "mallory"))...)
	wantPosted(t, post(t, c, "success", good), f, 1)
	c, f = newClient(t, newestFirst(st(1, "pending", status.FormatQueued(tree, 1, ""), "alpha"), st(2, "pending", status.FormatQueued(tree, 2, ""), "mallory"))...)
	wantPosted(t, post(t, c, "pending", status.FormatQueued(tree, 1, "")), f, 1)
}

func TestIgnoresOtherContextsForUnchanged(t *testing.T) {
	q := status.FormatQueued(tree, 1, "")
	elsewhere := st(2, "failure", "build broke", "alpha")
	elsewhere.Context = "ci"
	c, f := newClient(t, newestFirst(st(1, "pending", q, "alpha"), elsewhere)...)
	wantSkipped(t, post(t, c, "pending", q), f, "unchanged")
	c, f = newClient(t, elsewhere)
	wantPosted(t, post(t, c, "pending", q), f, 1)
}

// An untrusted account's copy of our status does not count as ours: verify ignores it.
func TestAnUntrustedCopyIsNotUnchanged(t *testing.T) {
	good := pass(tree)
	c, f := newClient(t, newestFirst(st(1, "failure", fail(tree), "alpha"), st(2, "success", good, "mallory"))...)
	wantPosted(t, post(t, c, "success", good), f, 1)
}

func manyOurs(n int) []github.Status {
	var all []github.Status
	for i := 1; i <= n; i++ {
		all = append(all, st(i, "pending", status.FormatRunning(tree, i, n, "", "", ""), "alpha"))
	}
	return newestFirst(all...)
}

// Statuses we posted count toward GitHub's cap of 1,000 per commit and context. At 900, only a final status goes
// out, so there is always room for it.
func TestKeepsRoomForTheFinalStatus(t *testing.T) {
	q := status.FormatQueued(other, 1, "")
	c, f := newClient(t, manyOurs(899)...)
	wantPosted(t, post(t, c, "pending", q), f, 1)

	c, f = newClient(t, manyOurs(900)...)
	wantSkipped(t, post(t, c, "pending", q), f, "limit")
	// A final status still goes out: success, failure, and error for no verdict.
	wantPosted(t, post(t, c, "success", pass(other)), f, 1)
	wantPosted(t, post(t, c, "failure", fail(other)), f, 2)
	wantPosted(t, post(t, c, "error", status.FormatNotTested(other, "disk full")), f, 3)
}

// GitHub's cap is per commit and context, whoever posted: another account's statuses use up the room too.
func TestEveryAccountsStatusesCountTowardTheLimit(t *testing.T) {
	var all []github.Status
	for i := 1; i <= 900; i++ {
		all = append(all, st(i, "pending", status.FormatRunning(tree, i, 900, "", "", ""), []string{"alpha", "beta"}[i%2]))
	}
	c, f := newClient(t, newestFirst(all...)...)
	wantSkipped(t, post(t, c, "pending", status.FormatQueued(other, 1, "")), f, "limit")
	wantPosted(t, post(t, c, "success", pass(other)), f, 1)
}

// Statuses of other contexts do not count.
func TestOtherContextsDoNotUseUpTheLimit(t *testing.T) {
	var all []github.Status
	for i := 1; i <= 950; i++ {
		s := st(i, "pending", "building", "alpha")
		s.Context = "ci"
		all = append(all, s)
	}
	c, f := newClient(t, newestFirst(all...)...)
	wantPosted(t, post(t, c, "pending", status.FormatQueued(other, 1, "")), f, 1)
}

// The listing stops at 1,000 statuses of all contexts, newest first. A full listing may hide older idem statuses, so
// the room left is unknown and only a final status goes out.
func TestAFullListingMeansTheRoomIsUnknown(t *testing.T) {
	var all []github.Status
	for i := 1; i <= github.StatusListLimit; i++ {
		s := st(i, "pending", "building", "alpha")
		s.Context = "ci"
		all = append(all, s)
	}
	c, f := newClient(t, newestFirst(all...)...)
	wantSkipped(t, post(t, c, "pending", status.FormatQueued(other, 1, "")), f, "limit")
	wantPosted(t, post(t, c, "failure", fail(other)), f, 1)
}

// Reuse: the tree already passed, so a pending or an error must not replace the success. A failure may.
func TestKeepsASuccessForTheSameTree(t *testing.T) {
	c, f := newClient(t, st(1, "success", pass(tree), "alpha"))
	wantSkipped(t, post(t, c, "pending", status.FormatQueued(tree, 1, "")), f, "kept success")
	wantSkipped(t, post(t, c, "pending", status.FormatRunning(tree, 1, 2, "e2e", "5s", "")), f, "kept success")
	wantSkipped(t, post(t, c, "error", status.FormatCancelled(tree)), f, "kept success")
	wantSkipped(t, post(t, c, "error", status.FormatNotTested(tree, "disk full")), f, "kept success")
	wantPosted(t, post(t, c, "failure", fail(tree)), f, 1)
}

func TestKeepsASuccessFromAnotherTrustedLoginAndCase(t *testing.T) {
	c, f := newClient(t, st(1, "success", pass(tree), "BETA"))
	p := Poster{API: c, Login: "alpha", Trusted: []string{"beta"}}
	res, err := p.PostIfChanged(context.Background(), Post{Owner: "o", Repo: "r", Sha: sha, State: "pending", Description: status.FormatQueued(tree, 1, "")})
	if err != nil || res.Posted || !strings.Contains(res.Why, "kept success") || len(f.posted) != 0 {
		t.Errorf("result %+v err %v posts %v", res, err, f.posted)
	}
}

func TestPostsPendingWhenTheSuccessIsForAnotherTree(t *testing.T) {
	c, f := newClient(t, st(1, "success", pass(other), "alpha"))
	wantPosted(t, post(t, c, "pending", status.FormatQueued(tree, 1, "")), f, 1)
	wantPosted(t, post(t, c, "error", status.FormatCancelled(tree)), f, 2)
}

// Only a success that verify would trust protects the tree: another account's success does not.
func TestAnotherAccountsSuccessDoesNotKeep(t *testing.T) {
	c, f := newClient(t, st(1, "success", pass(tree), "mallory"))
	wantPosted(t, post(t, c, "pending", status.FormatQueued(tree, 1, "")), f, 1)
}

// A success that a later status of ours replaced is no longer the newest.
func TestPostsPendingOverAFailure(t *testing.T) {
	c, f := newClient(t, newestFirst(st(1, "success", pass(tree), "alpha"), st(2, "failure", fail(tree), "alpha"))...)
	wantPosted(t, post(t, c, "pending", status.FormatQueued(tree, 1, "")), f, 1)
}

func TestKeepingASuccessNeedsNoStatusRoom(t *testing.T) {
	c, f := newClient(t, append([]github.Status{st(1000, "success", pass(tree), "alpha")}, manyOurs(900)[1:]...)...)
	wantSkipped(t, post(t, c, "pending", status.FormatQueued(tree, 1, "")), f, "kept success")
}

func TestRefusesWhatItCannotJudge(t *testing.T) {
	c, f := newClient(t)
	for _, bad := range []Post{
		{State: "pending", Description: "queued"}, // not an idem/1 line: the tree is unknown
		{State: "error", Description: ""},
		{State: "running", Description: status.FormatQueued(tree, 1, "")},
	} {
		bad.Owner, bad.Repo, bad.Sha = "o", "r", sha
		if _, err := (Poster{API: c, Login: "alpha"}).PostIfChanged(context.Background(), bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if _, err := (Poster{API: c}).PostIfChanged(context.Background(), Post{Owner: "o", Repo: "r", Sha: sha, State: "success", Description: pass(tree)}); err == nil {
		t.Error("accepted a poster with no login")
	}
	if len(f.posted) != 0 {
		t.Errorf("posted %v", f.posted)
	}
}

func TestReportsAFailedPost(t *testing.T) {
	c, f := newClient(t)
	f.failPost = true
	res, err := (Poster{API: c, Login: "alpha"}).PostIfChanged(context.Background(), Post{Owner: "o", Repo: "r", Sha: sha, State: "success", Description: pass(tree)})
	if err == nil || res.Posted {
		t.Errorf("result %+v err %v", res, err)
	}
}
