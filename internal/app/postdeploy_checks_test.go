package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// The checks a post-deploy target makes of what it did not build itself: whose comment releases a wait, and what
// a health endpoint must say.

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

const healthConfig = `version: 1
image:
  ref: ghcr.io/o/r-ci
  index: DIGEST
  platforms: {linux/arm64: DIGEST}
jobs:
  a: {steps: [{run: 'true'}]}
post-deploy:
  production:
    on: push
    url: https://example.dev
    timeout: 1s
    steps:
      - match: {health: {path: /api/health, field: build, expect: {ok: true}}}
`

// siteHosted sends every GET to the test site, keeping the path: the real run's https URL reaches it too.
type siteHosted struct{ base string }

func (h siteHosted) Get(ctx context.Context, u string) (int, []byte, error) {
	parsed, err := url.Parse(u)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.base+parsed.RequestURI(), nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

// match: health with expect: {ok: true}, through the real run (which posts) and a --url run (which does not). Only a
// 2xx JSON object whose ok is true and whose build names this commit passes.
func TestPostDeployHealthExpect(t *testing.T) {
	cases := []struct {
		name   string
		code   int
		body   string // %s is the commit's short sha
		exit   int
		reason string
	}{
		{"ok", 200, `{"ok":true,"build":"%s"}`, 0, ""},
		{"not ok", 200, `{"ok":false,"build":"%s"}`, 2, `health field "ok" is false, want true`},
		{"ok missing", 200, `{"build":"%s"}`, 2, `health response has no "ok" field`},
		{"not JSON", 200, `<html>%s</html>`, 2, "health response is not JSON"},
		{"503", 503, `{"ok":true,"build":"%s"}`, 2, "hosted /api/health answered HTTP 503"},
	}
	for _, tc := range cases {
		for _, override := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/url=%v", tc.name, override), func(t *testing.T) {
				work, sha := targetRepo(t, healthConfig)
				site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/api/health" {
						http.NotFound(w, r)
						return
					}
					w.WriteHeader(tc.code)
					fmt.Fprintf(w, tc.body, sha[:7])
				}))
				defer site.Close()
				hub := newTargetHub(t, sha)
				a, out := targetApp(t, work, hub, &fakeTarget{})
				o := PostDeployOptions{Target: "production"}
				if override {
					o.URL = site.URL // the --url fetcher, plain http
				} else {
					a.hosted = siteHosted{site.URL}
				}
				res, err := a.PostDeploy(context.Background(), o)
				if err != nil {
					t.Fatal(err)
				}
				if res.Outcome.Exit != tc.exit {
					t.Fatalf("outcome %+v, want exit %d\n%s", res.Outcome, tc.exit, out)
				}
				if !strings.Contains(out.String(), tc.reason) {
					t.Errorf("output lacks %q:\n%s", tc.reason, out)
				}
				var want []string
				switch {
				case override:
				case tc.exit == 0:
					want = []string{"idem/production pending", "idem/production success"}
				default:
					want = []string{"idem/production pending", "idem/production error"}
				}
				if got := hub.sent(); !slices.Equal(got, want) {
					t.Errorf("posts %v, want %v", got, want)
				}
			})
		}
	}
}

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
