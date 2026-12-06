package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The checks a post-deploy target makes of what it did not build itself: whose comment releases a wait.

const commentConfig = `version: 1
image:
  ref: ghcr.io/o/r-ci
  index: DIGEST
  platforms: {linux/arm64: DIGEST}
jobs:
  a: {steps: [{run: 'true'}]}
post-deploy:
  preview:
    on: pull_request
    url: https://pr-{pr}.example.dev
    timeout: 1s
    steps:
      - wait: {comment: "Preview (commit {sha7})", author: "Deploy-Bot[bot]"}
      - match: {run: 'true'}
`

func comment(login, body string) map[string]any {
	return map[string]any{"body": body, "user": map[string]any{"login": login}}
}

// A forged comment with the text comes first; the step's author's comment comes after it and releases the wait,
// whatever the case of its login. Both the real run and a --url run go through the same check.
func TestPostDeployCommentFromTheAuthorReleasesTheWait(t *testing.T) {
	site := httptest.NewServer(http.NotFoundHandler())
	defer site.Close()
	for _, url := range []string{"", site.URL} {
		t.Run("url="+url, func(t *testing.T) {
			work, sha := targetRepo(t, commentConfig)
			hub, fake := newTargetHub(t, sha), &fakeTarget{}
			hub.comments = []any{
				comment("mallory", "Preview (commit "+sha[:7]+")"),
				comment("deploy-bot[bot]", "Preview (commit "+sha[:7]+") is ready"),
			}
			a, out := targetApp(t, work, hub, fake)
			res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview", URL: url})
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome.Exit != 0 {
				t.Fatalf("outcome %+v\n%s", res.Outcome, out)
			}
			want := []string{"idem/preview pending", "idem/preview success"}
			if url != "" {
				want = nil
			}
			if got := hub.sent(); !slices.Equal(got, want) {
				t.Errorf("posts %v, want %v", got, want)
			}
		})
	}
}

// Only someone else posted the text: the wait never ends, the target is not tested, and the person is told whose
// comment was skipped. The status itself names no login.
func TestPostDeployForgedCommentIsNotTested(t *testing.T) {
	site := httptest.NewServer(http.NotFoundHandler())
	defer site.Close()
	for _, url := range []string{"", site.URL} {
		t.Run("url="+url, func(t *testing.T) {
			work, sha := targetRepo(t, commentConfig)
			hub, fake := newTargetHub(t, sha), &fakeTarget{}
			hub.comments = []any{comment("mallory", "Preview (commit "+sha[:7]+")")}
			a, out := targetApp(t, work, hub, fake)
			res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview", URL: url})
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome.Exit != 2 {
				t.Fatalf("outcome %+v, want exit 2", res.Outcome)
			}
			if !strings.Contains(out.String(), `is by "mallory", not "Deploy-Bot[bot]"`) {
				t.Errorf("output does not say whose comment was skipped:\n%s", out)
			}
			want := []string{"idem/preview pending", "idem/preview error"}
			if url != "" {
				want = nil
			}
			if got := hub.sent(); !slices.Equal(got, want) {
				t.Errorf("posts %v, want %v", got, want)
			}
			hub.mu.Lock()
			defer hub.mu.Unlock()
			for _, p := range hub.posts {
				if strings.Contains(p["description"], "mallory") {
					t.Errorf("the status names the commenter: %q", p["description"])
				}
			}
		})
	}
}
