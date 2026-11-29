package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func server(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{Token: "tok", BaseURL: srv.URL, backoff: time.Millisecond}
}

func TestPostStatusSendsAuthAndBody(t *testing.T) {
	var got map[string]string
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/o/r/statuses/abc" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(201)
		w.Write([]byte(`{}`))
	})
	if err := c.PostStatus(context.Background(), "o", "r", "abc", "success", "idem/1 …", "idem"); err != nil {
		t.Fatal(err)
	}
	if got["state"] != "success" || got["context"] != "idem" || got["description"] != "idem/1 …" {
		t.Errorf("body %v", got)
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
	got, err := c.Statuses(context.Background(), "o", "r", "abc")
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
	tree, err := c.CommitTree(context.Background(), "o", "r", "abc")
	if err != nil || tree != "t1" || calls.Load() != 3 {
		t.Fatalf("tree %q err %v calls %d", tree, err, calls.Load())
	}

	calls.Store(0)
	c2 := server(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(422)
		fmt.Fprint(w, `{"message":"No commit found for SHA: abc"}`)
	})
	_, err = c2.CommitTree(context.Background(), "o", "r", "abc")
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
	runs := []Run{
		{ID: 1, Event: "pull_request", Conclusion: "failure"},
		{ID: 2, Event: "pull_request", Conclusion: "success"},
		{ID: 3, Event: "push", Conclusion: "failure"},
		{ID: 4, Event: "workflow_run", Conclusion: "failure"},
	}
	rerun, push := SelectRerun(runs)
	if len(rerun) != 1 || rerun[0].ID != 1 {
		t.Errorf("rerun %v", rerun)
	}
	if len(push) != 1 || push[0].ID != 3 {
		t.Errorf("push %v", push)
	}
}

func TestTokenFromEnv(t *testing.T) {
	t.Setenv("GH_TOKEN", " from-gh ")
	t.Setenv("GITHUB_TOKEN", "from-github")
	if tok, err := Token(); err != nil || tok != "from-gh" {
		t.Errorf("token %q %v", tok, err)
	}
}
