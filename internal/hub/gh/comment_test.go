package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/status"
)

var (
	pullsOf    = regexp.MustCompile(`^/repos/o/r/commits/[0-9a-f]{40}/pulls$`)
	commentsOf = regexp.MustCompile(`^/repos/o/r/issues/(\d+)/comments$`)
	commentOf  = regexp.MustCompile(`^/repos/o/r/issues/comments/(\d+)$`)
)

// serveComments answers the pull request and comment calls of the fake.
func (f *fakeGitHub) serveComments(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	switch {
	case r.Method == http.MethodGet && pullsOf.MatchString(r.URL.Path):
		f.pullTries++
		if f.pullsStatus != 0 {
			w.WriteHeader(f.pullsStatus)
			w.Write([]byte(`{"message":"no"}`))
			return
		}
		if f.pullsBody != "" {
			w.Write([]byte(f.pullsBody))
			return
		}
		json.NewEncoder(w).Encode(f.pulls)
	case r.Method == http.MethodGet && commentsOf.MatchString(r.URL.Path):
		n, _ := strconv.Atoi(commentsOf.FindStringSubmatch(r.URL.Path)[1])
		json.NewEncoder(w).Encode(f.comments[n])
	case r.Method == http.MethodPost && commentsOf.MatchString(r.URL.Path):
		f.commentTries++
		if f.onCommentTry != nil {
			f.onCommentTry(f.commentTries)
		}
		if f.commentStatus != 0 {
			w.WriteHeader(f.commentStatus)
			w.Write([]byte(`{"message":"no"}`))
			return
		}
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		b["pull"] = commentsOf.FindStringSubmatch(r.URL.Path)[1]
		f.made = append(f.made, b)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"id": 900 + len(f.made)})
	case r.Method == http.MethodPatch && commentOf.MatchString(r.URL.Path):
		if f.commentStatus != 0 {
			w.WriteHeader(f.commentStatus)
			w.Write([]byte(`{"message":"no"}`))
			return
		}
		id, _ := strconv.ParseInt(commentOf.FindStringSubmatch(r.URL.Path)[1], 10, 64)
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		if f.edited == nil {
			f.edited = map[int64]string{}
		}
		f.edited[id] = b["body"]
		json.NewEncoder(w).Encode(map[string]any{"id": id})
	default:
		w.WriteHeader(404)
	}
}

// openPull is an open pull request into o/r, the repository the entries of these tests belong to.
func openPull(n int, head string) map[string]any {
	return map[string]any{"number": n, "state": "open", "head": map[string]string{"sha": head},
		"base": map[string]any{"ref": "main", "repo": map[string]any{"full_name": "o/r"}}}
}

func comment(id int64, login, body string) map[string]any {
	return map[string]any{"id": id, "body": body, "user": map[string]string{"login": login}}
}

func failedEntry(text string) api.OutboxEntry {
	e := entry(api.PostFinal, api.PostFailure, text)
	e.TargetURL = "http://127.0.0.1:7717/r/r-1"
	return e
}

// withComments turns the comment on, with a backoff short enough for a test.
func withComments(o *Options) { o.PRComment = true; o.CommentBackoff = time.Millisecond }

// withLog sends the poster's log to the returned buffer.
func withLog() (*bytes.Buffer, func(*Options)) {
	var b bytes.Buffer
	return &b, func(o *Options) { o.Log = &b }
}

func (f *fakeGitHub) madeComments() []map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]string(nil), f.made...)
}

func TestTheStatusLinksToTheRunPage(t *testing.T) {
	f := newGitHub(t)
	p, _ := newPoster(t, f)
	e := entry(api.PostQueued, api.PostPending, "queued")
	e.TargetURL = "http://127.0.0.1:7717/r/r-1"
	deliver(t, p, e)
	deliver(t, p, entry(api.PostRunning, api.PostPending, "running"))
	got := f.posts()
	if len(got) != 2 || got[0]["target_url"] != "http://127.0.0.1:7717/r/r-1" {
		t.Fatalf("posted %v", got)
	}
	if _, has := got[1]["target_url"]; has {
		t.Errorf("a post without a link sent %q", got[1]["target_url"])
	}
}

func TestAFailureCommentsOnceOnTheOpenPullRequestAndNamesOnlyTheFailedJobs(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{openPull(7, sha)}
	p, _ := newPoster(t, f, withComments)
	deliver(t, p, failedEntry("failed: lint,e2e"))
	got := f.madeComments()
	if len(got) != 1 || got[0]["pull"] != "7" {
		t.Fatalf("comments %v", got)
	}
	body := got[0]["body"]
	for _, want := range []string{commentMarker, "`lint`", "`e2e`", "http://127.0.0.1:7717/r/r-1", sha[:7]} {
		if !strings.Contains(body, want) {
			t.Errorf("the comment lacks %q:\n%s", want, body)
		}
	}
	// Only the failed jobs, the commit and the link: no tree, no log, no status text, no job that passed.
	for _, bad := range []string{tree, "idem/1", "passed", "log"} {
		if strings.Contains(body, bad) {
			t.Errorf("the comment has %q:\n%s", bad, body)
		}
	}
}

func TestACutFailureListSaysSo(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{openPull(7, sha)}
	p, _ := newPoster(t, f, withComments)
	var names []string
	for i := 0; i < 40; i++ {
		names = append(names, "job-"+strconv.Itoa(i))
	}
	line := status.Format(status.Attestation{Tree: tree, Failed: append([]string{"lint"}, names...)})
	deliver(t, p, failedEntry(strings.TrimPrefix(line, "idem/1 tree="+tree+" ")))
	got := f.madeComments()
	if len(got) != 1 || !strings.Contains(got[0]["body"], "`lint`") || !strings.Contains(got[0]["body"], "more") {
		t.Errorf("comments %v", got)
	}
}

// Delivering the same failure again, or a newer failure of the same pull request, changes the one comment and never adds
// another.
func TestTheCommentIsUpdatedNotRepeated(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{openPull(7, sha)}
	p, _ := newPoster(t, f, withComments)
	deliver(t, p, failedEntry("failed: lint"))
	first := f.madeComments()[0]["body"]
	f.comments = map[int][]map[string]any{7: {
		comment(1, "someone", "looks good to me"),
		comment(901, f.login, first),
	}}
	deliver(t, p, failedEntry("failed: lint")) // the same again: nothing to change
	if n := len(f.madeComments()); n != 1 {
		t.Fatalf("%d comments after a repeat", n)
	}
	if len(f.edited) != 0 {
		t.Errorf("an unchanged comment was patched: %v", f.edited)
	}
	deliver(t, p, failedEntry("failed: lint,test")) // a new failure of the same pull request
	if n := len(f.madeComments()); n != 1 {
		t.Fatalf("%d comments after a newer failure, want the one to be changed", n)
	}
	if body := f.edited[901]; !strings.Contains(body, "`test`") || !strings.Contains(body, commentMarker) {
		t.Errorf("edited %v", f.edited)
	}
}

// A comment with the marker that somebody else wrote is theirs: it is not edited, and ours is made next to it.
func TestACommentOfAnotherAccountIsNotTouched(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{openPull(7, sha)}
	f.comments = map[int][]map[string]any{7: {comment(5, "stranger", commentMarker+"\nforged")}}
	p, _ := newPoster(t, f, withComments)
	deliver(t, p, failedEntry("failed: lint"))
	if len(f.edited) != 0 || len(f.madeComments()) != 1 {
		t.Errorf("edited %v, made %v", f.edited, f.madeComments())
	}
}

func TestEveryOpenPullRequestOfTheCommitGetsItsOwnComment(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{
		openPull(7, sha), openPull(8, sha),
		openPull(9, other), // its head moved on: this failure says nothing about it
		{"number": 10, "state": "closed", "head": map[string]string{"sha": sha}},
	}
	p, _ := newPoster(t, f, withComments)
	deliver(t, p, failedEntry("failed: lint"))
	got := f.madeComments()
	if len(got) != 2 || got[0]["pull"] != "7" || got[1]["pull"] != "8" {
		t.Errorf("comments %v", got)
	}
}

func TestOnlyAFinalFailureComments(t *testing.T) {
	for name, e := range map[string]api.OutboxEntry{
		"success": entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s"),
		"error":   entry(api.PostFinal, api.PostError, "not tested: e2e too slow"),
		"pending": entry(api.PostRunning, api.PostPending, "running"),
		"queued":  entry(api.PostQueued, api.PostPending, "queued"),
	} {
		f := newGitHub(t)
		f.pulls = []map[string]any{openPull(7, sha)}
		p, _ := newPoster(t, f, withComments)
		deliver(t, p, e)
		if n := len(f.madeComments()); n != 0 {
			t.Errorf("%s: %d comments", name, n)
		}
		if f.lookups != 0 {
			t.Errorf("%s: looked for a pull request", name)
		}
	}
}

// The comment is off unless hub.yml turns it on, and a hub that has it off does not even look for pull requests.
func TestWithTheCommentOffNothingIsLookedUp(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{openPull(7, sha)}
	p, _ := newPoster(t, f)
	deliver(t, p, failedEntry("failed: lint"))
	if f.lookups != 0 || len(f.madeComments()) != 0 {
		t.Errorf("%d lookups, comments %v", f.lookups, f.madeComments())
	}
}

func TestNoPullRequestMeansNoComment(t *testing.T) {
	f := newGitHub(t)
	p, _ := newPoster(t, f, withComments)
	deliver(t, p, failedEntry("failed: lint"))
	if n := len(f.madeComments()); n != 0 {
		t.Errorf("%d comments", n)
	}
}

// The comment uses the post's own token and login: one read of the token for the whole delivery.
func TestTheCommentUsesTheTokenOfItsPost(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{openPull(7, sha)}
	p, reads := newPoster(t, f, withComments)
	deliver(t, p, failedEntry("failed: lint"))
	if *reads != 1 {
		t.Errorf("the token was read %d times for one post and its comment", *reads)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.auth {
		if a != "Bearer token-1" {
			t.Errorf("a call went out with %q", a)
		}
	}
}

// The comment is best effort: whatever goes wrong with it, the final status counts as delivered, so a failing comment
// never keeps the outbox entry (and the run's last post) waiting. A failure that may pass (GitHub or the network down, a
// rate limit) is tried a bounded number of times with the post; one that never will pass is tried once.
func TestACommentThatFailsNeverKeepsTheFinalStatusUndelivered(t *testing.T) {
	type tries func(f *fakeGitHub) int
	commentTries := func(f *fakeGitHub) int { return f.commentTries }
	pullTries := func(f *fakeGitHub) int { return f.pullTries }
	for name, c := range map[string]struct {
		set   func(f *fakeGitHub)
		tries tries
		want  int
	}{
		"comment 502":                {func(f *fakeGitHub) { f.commentStatus = 502 }, commentTries, commentAttempts},
		"comment 500":                {func(f *fakeGitHub) { f.commentStatus = 500 }, commentTries, commentAttempts},
		"comment 429":                {func(f *fakeGitHub) { f.commentStatus = 429 }, commentTries, commentAttempts},
		"comment 408":                {func(f *fakeGitHub) { f.commentStatus = 408 }, commentTries, commentAttempts},
		"listing 503":                {func(f *fakeGitHub) { f.pullsStatus = 503 }, pullTries, commentAttempts},
		"comment 403 is not retried": {func(f *fakeGitHub) { f.commentStatus = 403 }, commentTries, 1},
		"listing 404 is not retried": {func(f *fakeGitHub) { f.pullsStatus = 404 }, pullTries, 1},
		"a body that does not decode is not retried": {func(f *fakeGitHub) { f.pullsBody = `[{"number":"seven","state":"open"}]` }, pullTries, 1},
		"a body that is cut off is not retried":      {func(f *fakeGitHub) { f.pullsBody = `[{"number":7,` }, pullTries, 1},
	} {
		f := newGitHub(t)
		f.pulls = []map[string]any{openPull(7, sha)}
		c.set(f)
		logged, withTheLog := withLog()
		p, _ := newPoster(t, f, withComments, withTheLog)
		code, err := p.Post(context.Background(), failedEntry("failed: lint"))
		if err != nil || code/100 != 2 {
			t.Errorf("%s: the post gave %d, %v; want it delivered", name, code, err)
		}
		if n := len(f.posts()); n != 1 {
			t.Errorf("%s: the status was posted %d times", name, n)
		}
		if got := c.tries(f); got != c.want {
			t.Errorf("%s: %d tries, want %d", name, got, c.want)
		}
		if n := len(f.madeComments()); n != 0 {
			t.Errorf("%s: %d comments were made", name, n)
		}
		if !strings.Contains(logged.String(), "no pull request comment") || strings.Contains(logged.String(), "token-") {
			t.Errorf("%s: the log does not say the comment was left out (or leaks the token):\n%s", name, logged)
		}
	}
}

// A comment that fails once and then works is made, and still with one post of the status.
func TestACommentThatFailsOnceIsMadeOnTheNextTry(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{openPull(7, sha)}
	f.commentStatus = 502
	p, _ := newPoster(t, f, withComments)
	f.onCommentTry = func(n int) {
		if n == 2 {
			f.commentStatus = 0
		}
	}
	deliver(t, p, failedEntry("failed: lint"))
	if n := len(f.madeComments()); n != 1 || len(f.posts()) != 1 {
		t.Errorf("%d comments, %d status posts", n, len(f.posts()))
	}
}

// A stop (the hub closing) ends the wait between tries.
func TestAStopEndsTheWaitBetweenCommentTries(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{openPull(7, sha)}
	f.commentStatus = 502
	p, _ := newPoster(t, f, withComments, func(o *Options) { o.CommentBackoff = time.Hour })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, err := p.Post(ctx, failedEntry("failed: lint"))
		if err != nil || code/100 != 2 {
			t.Errorf("the post gave %d, %v", code, err)
		}
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the post kept waiting after the stop")
	}
}

// A pull request of another repository (a fork's) can come back from commits/<sha>/pulls. Its number belongs to that
// repository, so the comment would land on an unrelated pull request of this one: only pull requests whose base is this
// repository get a comment.
func TestAPullRequestIntoAnotherRepositoryGetsNoComment(t *testing.T) {
	f := newGitHub(t)
	other := openPull(5, sha)
	other["base"] = map[string]any{"ref": "main", "repo": map[string]any{"full_name": "upstream/r"}}
	noBase := map[string]any{"number": 6, "state": "open", "head": map[string]string{"sha": sha}}
	f.pulls = []map[string]any{other, noBase, openPull(7, sha)}
	p, _ := newPoster(t, f, withComments)
	deliver(t, p, failedEntry("failed: lint"))
	if got := f.madeComments(); len(got) != 1 || got[0]["pull"] != "7" {
		t.Errorf("comments %v, want only the one on #7", got)
	}
}

// GitHub names are not case sensitive.
func TestTheBaseRepositoryIsMatchedWithoutRegardToCase(t *testing.T) {
	f := newGitHub(t)
	pr := openPull(7, sha)
	pr["base"] = map[string]any{"ref": "main", "repo": map[string]any{"full_name": "O/R"}}
	f.pulls = []map[string]any{pr}
	p, _ := newPoster(t, f, withComments)
	deliver(t, p, failedEntry("failed: lint"))
	if n := len(f.madeComments()); n != 1 {
		t.Errorf("%d comments", n)
	}
}

func TestACommentErrorNeverCarriesTheToken(t *testing.T) {
	f := newGitHub(t)
	f.pulls = []map[string]any{openPull(7, sha)}
	f.commentStatus = 500
	logged, withTheLog := withLog()
	p, _ := newPoster(t, f, withComments, withTheLog)
	code, err := p.Post(context.Background(), failedEntry("failed: lint"))
	if err != nil || code/100 != 2 {
		t.Errorf("the post gave %d, %v", code, err)
	}
	if !strings.Contains(logged.String(), "500") || strings.Contains(logged.String(), "token-") {
		t.Errorf("log %q", logged)
	}
}
