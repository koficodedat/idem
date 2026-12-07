//go:build docker

package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

// A target's job that hangs, in real containers (design §4.8.6, §4.9). The job sleeps with no output, CPU or disk
// use. With the network off it is hung and fails; with the network on it may be waiting on something, so the attempt
// is not tested. A job named before the match that failed ends the attempt as not tested.
func TestPostDeployHungJobInContainers(t *testing.T) {
	platform := dockerPlatform(t)
	cases := []struct {
		name    string
		network bool
		early   bool // name the job in a step before the match
		exit    int
		posts   []string
		suffix  string
		failed  []string
	}{
		{"network off", false, false, 1, []string{"idem/preview pending", "idem/preview failure"}, "failed: e2e", []string{"e2e"}},
		{"network on", true, false, 3, []string{"idem/preview pending", "idem/preview error"}, "not tested: no progress", nil},
		{"named before the match", false, true, 2, []string{"idem/preview pending", "idem/preview error"}, "not tested: e2e failed", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `<script src="/assets/index-aaa.js"></script>`)
			}))
			defer srv.Close()
			build := "[build]"
			if tc.early {
				build = "[build, e2e]"
			}
			cfg := busyboxConfig(platform, `  build: {steps: [{run: 'mkdir dist && echo "<script src=\"/assets/index-aaa.js\"></script>" > dist/index.html'}]}
  e2e: {post-deploy: true, needs: [build], network: `+fmt.Sprint(tc.network)+`, hang: 10s, steps: [{run: 'sleep 600'}]}
post-deploy:
  preview:
    on: push
    url: `+srv.URL+`
    timeout: 60s
    steps:
      - wait: {url: `+srv.URL+`}
      - jobs: `+build+`
      - match: {entry: {file: dist/index.html, pattern: '/assets/(index-[\w-]+\.js)'}}
      - jobs: [e2e]
`)
			work, sha := targetRepo(t, cfg)
			// The scheduler is on (observe): the hang rule needs it.
			if err := os.WriteFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "idem", "config.yml"), []byte("scheduler: observe\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			hub := newTargetHub(t, sha)
			a, err := Open(work, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			a.GitHub = &github.Client{BaseURL: hub.srv.URL, Token: "t"}
			a.hosted = trustedHosted{srv.Client()}
			start := time.Now()
			res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview"})
			if err != nil {
				t.Fatal(err)
			}
			if took := time.Since(start); took > 45*time.Second {
				t.Errorf("took %s, want under 45s", took)
			}
			if res.Outcome.Exit != tc.exit {
				t.Errorf("exit %d (%s), want %d", res.Outcome.Exit, res.Outcome.Reason, tc.exit)
			}
			if got := hub.sent(); !slices.Equal(got, tc.posts) {
				t.Errorf("posts %v, want %v", got, tc.posts)
			}
			hub.mu.Lock()
			if n := len(hub.posts); n > 0 {
				if d := hub.posts[n-1]["description"]; !strings.HasSuffix(d, tc.suffix) {
					t.Errorf("description %q does not end %q", d, tc.suffix)
				}
			}
			hub.mu.Unlock()
			if !slices.Equal(res.Run.Failed, tc.failed) {
				t.Errorf("Failed %v, want %v", res.Run.Failed, tc.failed)
			}
			if left := leftovers(t, res.Run.ID); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}
