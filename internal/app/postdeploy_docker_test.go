//go:build docker

package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/github"
)

// trustedHosted fetches with the test server's own client, which trusts its certificate.
type trustedHosted struct{ c *http.Client }

func (h trustedHosted) Get(ctx context.Context, u string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := h.c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

// leftovers lists the containers and volumes still labeled with the run.
func leftovers(t *testing.T, runID string) []string {
	t.Helper()
	var out []string
	for _, args := range [][]string{
		{"ps", "-a", "-q", "--filter", "label=idem.run=" + runID},
		{"volume", "ls", "-q", "--filter", "label=idem.run=" + runID},
	} {
		b, err := exec.Command("docker", args...).Output()
		if err != nil {
			t.Fatalf("docker %v: %v", args, err)
		}
		out = append(out, strings.Fields(string(b))...)
	}
	return out
}

// A post-deploy target end to end in real containers: the build writes dist/index.html, the hosted page is a
// TLS test server, and the post-deploy job sees the target's env.
func TestPostDeployTargetInContainers(t *testing.T) {
	platform := dockerPlatform(t)
	cases := []struct {
		name   string
		served string // the asset the hosted page names
		check  string // the post-deploy job's script
		exit   int
		posts  []string
	}{
		{"green", "index-aaa.js", `test "$E2E_BASE_URL" = "%s"`, 0,
			[]string{"idem/preview pending", "idem/preview success"}},
		{"other asset", "index-bbb.js", `test "$E2E_BASE_URL" = "%s"`, 2,
			[]string{"idem/preview pending", "idem/preview error"}},
		{"failing job", "index-aaa.js", `test "$E2E_BASE_URL" = "nope"`, 1,
			[]string{"idem/preview pending", "idem/preview failure"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `<script src="/assets/%s"></script>`, tc.served)
			}))
			defer srv.Close()
			check := tc.check
			if strings.Contains(check, "%s") {
				check = fmt.Sprintf(check, srv.URL)
			}
			cfg := busyboxConfig(platform, `  build: {steps: [{run: 'mkdir dist && echo "<script src=\"/assets/index-aaa.js\"></script>" > dist/index.html'}]}
  e2e: {post-deploy: true, needs: [build], steps: [{run: '`+check+`'}]}
post-deploy:
  preview:
    on: push
    url: `+srv.URL+`
    env: {E2E_BASE_URL: "{url}"}
    timeout: 10s
    steps:
      - wait: {url: `+srv.URL+`}
      - jobs: [build]
      - match: {entry: {file: dist/index.html, pattern: '/assets/(index-[\w-]+\.js)'}}
      - jobs: [e2e]
`)
			work, sha := targetRepo(t, cfg)
			hub := newTargetHub(t, sha)
			a, err := Open(work, io.Discard) // a real Docker workspace: no openSession seam
			if err != nil {
				t.Fatal(err)
			}
			a.GitHub = &github.Client{BaseURL: hub.srv.URL, Token: "t"}
			a.hosted = trustedHosted{srv.Client()}
			res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome.Exit != tc.exit {
				t.Errorf("exit %d (%s), want %d", res.Outcome.Exit, res.Outcome.Reason, tc.exit)
			}
			if got := hub.sent(); !slices.Equal(got, tc.posts) {
				t.Errorf("posts %v, want %v", got, tc.posts)
			}
			if left := leftovers(t, res.Run.ID); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}
