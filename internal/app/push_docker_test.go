//go:build docker

package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const busyboxIndex = "sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

// The whole loop: git push → pre-push runs the gates in containers → pass record → git sends → the
// reference-transaction hook posts idem success to GitHub.
func TestPushRunsGatesAndPosts(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	platform, err := exec.Command("docker", "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}").Output()
	if err != nil {
		t.Skip("docker not available")
	}
	cfg := "version: 1\nimage:\n  ref: busybox\n  index: " + busyboxIndex + "\n  platforms:\n    " + strings.TrimSpace(string(platform)) + ": " + busyboxIndex +
		"\nlimits: {run: 2m, job: 1m}\njobs:\n  check: {steps: [{run: 'test -f .idem.yml && echo checked'}]}\n  secrets: {live: true, uses: idem/secrets}\n"
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(cfg), 0o644)
	e.mustGit("add", ".idem.yml")
	e.mustGit("commit", "-q", "-m", "gates")
	sha := e.mustGit("rev-parse", "HEAD")
	out, err := e.git("push", "origin", "main")
	if err != nil {
		t.Fatalf("push failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "✓ check") || !strings.Contains(out, "✓ secrets") || !strings.Contains(out, "idem: passed") {
		t.Errorf("run view:\n%s", out)
	}
	if gh.count() != 1 || gh.posts[0]["state"] != "success" || !strings.HasSuffix(gh.posts[0]["path"], sha) {
		t.Fatalf("posts %v\n%s", gh.posts, out)
	}
	if p := e.store().ReadPass(sha); p == nil || p.Image.Digest != busyboxIndex {
		t.Errorf("pass record %+v", p)
	}

	// A failing gate cancels the push.
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(strings.Replace(cfg, "test -f .idem.yml", "test -f missing", 1)), 0o644)
	e.mustGit("commit", "-q", "-am", "breaks")
	if out, err := e.git("push", "origin", "main"); err == nil || !strings.Contains(out, "✗ check") {
		t.Fatalf("a failing gate did not stop the push: %v\n%s", err, out)
	}
	if remote := e.mustGit("rev-parse", "origin/main"); remote != sha {
		t.Error("the failing commit reached the remote")
	}
}
