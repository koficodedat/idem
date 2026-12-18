package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var sha = strings.Repeat("a", 40)

func server(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{Token: "tok", BaseURL: srv.URL, backoff: time.Millisecond}
}

func TestPostStatusSendsAuthAndBody(t *testing.T) {
	var got map[string]string
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/o/r/statuses/"+sha {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(201)
		w.Write([]byte(`{}`))
	})
	if err := c.PostStatus(context.Background(), "o", "r", sha, "success", "idem/1 …", "idem"); err != nil {
		t.Fatal(err)
	}
	if got["state"] != "success" || got["context"] != "idem" || got["description"] != "idem/1 …" {
		t.Errorf("body %v", got)
	}
}

// PostStatusURL sends target_url when it is set; PostStatus never sends one.
func TestPostStatusURLSendsTheTargetURLOnlyWhenSet(t *testing.T) {
	var bodies []map[string]string
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		var got map[string]string
		json.NewDecoder(r.Body).Decode(&got)
		bodies = append(bodies, got)
		w.WriteHeader(201)
		w.Write([]byte(`{"id": 42, "state": "pending"}`))
	})
	id, err := c.PostStatusURL(context.Background(), "o", "r", sha, "pending", "d", "idem/preview", "https://pr-7.example.dev")
	if err != nil {
		t.Fatal(err)
	}
	if id != 42 { // the created status's id, to tell this post from a later one
		t.Errorf("id %d, want 42", id)
	}
	if err := c.PostStatus(context.Background(), "o", "r", sha, "success", "d", "idem"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PostStatusURL(context.Background(), "o", "r", sha, "success", "d", "idem", ""); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 3 {
		t.Fatalf("bodies %v", bodies)
	}
	if b := bodies[0]; b["target_url"] != "https://pr-7.example.dev" || b["context"] != "idem/preview" || b["state"] != "pending" {
		t.Errorf("body %v", b)
	}
	for _, b := range bodies[1:] {
		if _, ok := b["target_url"]; ok {
			t.Errorf("body %v has a target_url", b)
		}
	}
}

func TestStatusesPaginates(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		n := 100
		if page == 2 {
			n = 3
		}
		var out []Status
		for i := range n {
			out = append(out, Status{ID: int64(page*1000 + i), Context: "idem"})
		}
		json.NewEncoder(w).Encode(out)
	})
	got, err := c.Statuses(context.Background(), "o", "r", sha)
	if err != nil || len(got) != 103 {
		t.Fatalf("%d statuses, %v", len(got), err)
	}
}

func TestRetriesServerErrorsButNotClientErrors(t *testing.T) {
	var calls atomic.Int32
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(502)
			return
		}
		fmt.Fprint(w, `{"tree":{"sha":"t1"}}`)
	})
	tree, err := c.CommitTree(context.Background(), "o", "r", sha)
	if err != nil || tree != "t1" || calls.Load() != 3 {
		t.Fatalf("tree %q err %v calls %d", tree, err, calls.Load())
	}

	calls.Store(0)
	c2 := server(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(422)
		fmt.Fprint(w, `{"message":"No commit found for SHA: abc"}`)
	})
	_, err = c2.CommitTree(context.Background(), "o", "r", sha)
	if !IsNotFound(err) || calls.Load() != 1 {
		t.Fatalf("err %v calls %d: a 4xx must not be retried", err, calls.Load())
	}
}

func TestGivesUpAfterRetries(t *testing.T) {
	var calls atomic.Int32
	c := server(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(503) })
	if _, err := c.OwnerType(context.Background(), "o", "r"); err == nil || calls.Load() != 3 {
		t.Fatalf("err %v calls %d", err, calls.Load())
	}
}

// Ported from runs.test.ts.
func TestSelectRerun(t *testing.T) {
	ci := ".github/workflows/ci.yml"
	runs := []Run{
		{ID: 1, Path: ci, Event: "pull_request", Conclusion: "failure"},
		{ID: 2, Path: ci, Event: "pull_request", Conclusion: "success"},
		{ID: 3, Path: ci, Event: "push", Conclusion: "failure"},
		{ID: 4, Path: ci, Event: "workflow_run", Conclusion: "failure"},
		{ID: 5, Path: ".github/workflows/preview.yml", Event: "pull_request", Conclusion: "failure"},
	}
	rerun, push := SelectRerun(runs, ci)
	if len(rerun) != 1 || rerun[0].ID != 1 {
		t.Errorf("rerun %v", rerun)
	}
	if len(push) != 1 || push[0].ID != 3 {
		t.Errorf("push %v", push)
	}
}

func TestSelectRerunPullRequestTarget(t *testing.T) {
	ci := ".github/workflows/ci.yml"
	runs := []Run{
		{ID: 1, Path: ci, Event: "pull_request_target", Conclusion: "failure"},
		{ID: 2, Path: ci, Event: "pull_request_target", Conclusion: "success"},
		{ID: 3, Path: ci, Event: "pull_request_target", Conclusion: "cancelled"},
		{ID: 4, Path: ci, Event: "pull_request_target", Conclusion: ""},
	}
	rerun, push := SelectRerun(runs, ci)
	if len(rerun) != 1 || rerun[0].ID != 1 {
		t.Errorf("rerun %v: only the failed pull_request_target run", rerun)
	}
	if len(push) != 0 {
		t.Errorf("push %v", push)
	}
}

func TestSelectRerunMixedEvents(t *testing.T) {
	ci := ".github/workflows/ci.yml"
	runs := []Run{
		{ID: 1, Path: ci, Event: "pull_request", Conclusion: "failure"},
		{ID: 2, Path: ci, Event: "pull_request_target", Conclusion: "failure"},
		{ID: 3, Path: ci, Event: "push", Conclusion: "failure"},
		{ID: 4, Path: ".github/workflows/other.yml", Event: "pull_request_target", Conclusion: "failure"},
		{ID: 5, Path: ci, Event: "pull_request_target", Conclusion: "success"},
	}
	rerun, push := SelectRerun(runs, ci)
	if len(rerun) != 2 || rerun[0].ID != 1 || rerun[1].ID != 2 {
		t.Errorf("rerun %v: want runs 1 and 2, in order", rerun)
	}
	if len(push) != 1 || push[0].ID != 3 {
		t.Errorf("push %v: a push run is reported, never rerun", push)
	}
}

// Events that look like pull_request_target but are not it, and other triggers, are never rerun.
func TestSelectRerunIgnoresOtherEvents(t *testing.T) {
	ci := ".github/workflows/ci.yml"
	var runs []Run
	for i, ev := range []string{"workflow_run", "workflow_dispatch", "schedule", "pull_request_review", "pull_request_review_comment",
		"pull_request_target_x", "Pull_Request_Target", " pull_request_target", ""} {
		runs = append(runs, Run{ID: int64(i + 1), Path: ci, Event: ev, Conclusion: "failure"})
	}
	rerun, push := SelectRerun(runs, ci)
	if len(rerun) != 0 || len(push) != 0 {
		t.Errorf("rerun %v push %v: nothing to select", rerun, push)
	}
}

func TestRunActive(t *testing.T) {
	for status, want := range map[string]bool{"queued": true, "in_progress": true, "waiting": true, "requested": true,
		"pending": true, "completed": false, "": false} {
		if got := (Run{Status: status}).Active(); got != want {
			t.Errorf("Active(%q) = %v", status, got)
		}
	}
}

func TestPostedBy(t *testing.T) {
	var s Status
	if s.PostedBy([]string{"", "a"}) {
		t.Error("a status with no creator is posted by nobody")
	}
	s.Creator = &struct {
		Login string `json:"login"`
	}{"Alpha"}
	for _, c := range []struct {
		logins []string
		want   bool
	}{{[]string{"alpha"}, true}, {[]string{"beta", "ALPHA"}, true}, {[]string{"beta"}, false}, {nil, false}} {
		if got := s.PostedBy(c.logins); got != c.want {
			t.Errorf("PostedBy(%v) = %v", c.logins, got)
		}
	}
}

func TestLogin(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/user" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		w.Write([]byte(`{"login":"alpha","id":1}`))
	})
	if got, err := c.Login(context.Background()); err != nil || got != "alpha" {
		t.Errorf("login %q %v", got, err)
	}
}

func TestTokenFromEnv(t *testing.T) {
	t.Setenv("GH_TOKEN", " from-gh ")
	if tok, err := Token(); err != nil || tok != "from-gh" {
		t.Errorf("token %q %v", tok, err)
	}
}

func TestBadShaNeverReachesTheAPI(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("request sent: %s", r.URL.Path) })
	for _, bad := range []string{"../../user", "abc", strings.Repeat("g", 40)} {
		if err := c.PostStatus(context.Background(), "o", "r", bad, "success", "d", "idem"); err == nil {
			t.Errorf("sha %q accepted", bad)
		}
		if _, err := c.Statuses(context.Background(), "o", "r", bad); err == nil {
			t.Errorf("sha %q accepted", bad)
		}
	}
}

func TestRunsForCommitPaginates(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if r.URL.Query().Get("head_sha") != sha {
			t.Errorf("head_sha %q", r.URL.Query().Get("head_sha"))
		}
		n := 100
		if page == 2 {
			n = 1
		}
		runs := make([]Run, n)
		for i := range runs {
			runs[i] = Run{ID: int64(page*1000 + i)}
		}
		json.NewEncoder(w).Encode(map[string]any{"total_count": 101, "workflow_runs": runs})
	})
	got, err := c.RunsForCommit(context.Background(), "o", "r", sha)
	if err != nil || len(got) != 101 {
		t.Fatalf("%d runs, %v", len(got), err)
	}
}

func TestTruncatedBodyIsRetried(t *testing.T) {
	var calls atomic.Int32
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(200)
			w.Write([]byte(`{"tree":`)) // connection closes short of Content-Length
			return
		}
		fmt.Fprint(w, `{"tree":{"sha":"t1"}}`)
	})
	tree, err := c.CommitTree(context.Background(), "o", "r", sha)
	if err != nil || tree != "t1" || calls.Load() != 2 {
		t.Fatalf("tree %q err %v calls %d", tree, err, calls.Load())
	}
}

func TestIssueCommentsFollowsPages(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/issues/7/comments" {
			t.Errorf("path %s", r.URL.Path)
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		n := 100
		if page == 2 {
			n = 2
		}
		var out []map[string]any
		for i := range n {
			out = append(out, map[string]any{"body": fmt.Sprintf("c%d-%d", page, i),
				"user": map[string]any{"login": fmt.Sprintf("u%d", i)}})
		}
		if page == 2 {
			out[1]["user"] = nil // a deleted account
		}
		json.NewEncoder(w).Encode(out)
	})
	got, err := c.IssueComments(context.Background(), "o", "r", 7)
	if err != nil || len(got) != 102 {
		t.Fatalf("got %d, %v", len(got), err)
	}
	if got[0] != (Comment{Body: "c1-0", Login: "u0"}) || got[101] != (Comment{Body: "c2-1"}) {
		t.Errorf("first %+v last %+v", got[0], got[101])
	}
}

func TestIssueCommentsCarryTheirID(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"id":41,"body":"hello","user":{"login":"bot"}}]`))
	})
	got, err := c.IssueComments(context.Background(), "o", "r", 7)
	if err != nil || len(got) != 1 || got[0] != (Comment{ID: 41, Body: "hello", Login: "bot"}) {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestCreateAndUpdateIssueComment(t *testing.T) {
	var calls []string
	var bodies []map[string]string
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		w.WriteHeader(201)
		w.Write([]byte(`{"id":55}`))
	})
	id, err := c.CreateIssueComment(context.Background(), "o", "r", 7, "first")
	if err != nil || id != 55 {
		t.Fatalf("create: %d, %v", id, err)
	}
	if err := c.UpdateIssueComment(context.Background(), "o", "r", 55, "second"); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "POST /repos/o/r/issues/7/comments" || calls[1] != "PATCH /repos/o/r/issues/comments/55" {
		t.Errorf("calls %v", calls)
	}
	if bodies[0]["body"] != "first" || bodies[1]["body"] != "second" {
		t.Errorf("bodies %v", bodies)
	}
}

func TestPullDecodesStateAndHead(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/pulls/9" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.Write([]byte(`{"number":9,"state":"closed","head":{"sha":"` + sha + `"}}`))
	})
	p, err := c.Pull(context.Background(), "o", "r", 9)
	if err != nil || p.State != "closed" || p.Head.Sha != sha || p.Number != 9 {
		t.Fatalf("%+v, %v", p, err)
	}
}

func TestPullDecodesBase(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"number":9,"state":"open","head":{"sha":"` + sha + `"},"base":{"ref":"main","repo":{"full_name":"o/r"}}}`))
	})
	p, err := c.Pull(context.Background(), "o", "r", 9)
	if err != nil || p.Base.Ref != "main" || p.Base.Repo.FullName != "o/r" {
		t.Fatalf("%+v, %v", p, err)
	}
}
