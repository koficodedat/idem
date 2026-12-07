package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const targetsConfig = `version: 1
image: {ref: ghcr.io/o/r-ci}
jobs:
  a: {steps: [{run: 'true'}]}
  e2e: {post-deploy: true, steps: [{run: 'true'}]}
post-deploy:
  production:
    on: push
    url: https://example.dev
    steps: [{match: {run: 'true'}}, {jobs: [e2e]}]
  preview:
    on: pull_request
    url: https://pr-{pr}.example.dev
    hint: see the runbook
    steps: [{jobs: [e2e]}, {match: {run: 'true'}}]
`

// targetsRepo makes a repository whose origin is github.com/o/r with targetsConfig committed, makes it the working
// directory, and points idem at a GitHub that counts the status posts it gets.
func targetsRepo(t *testing.T) *atomic.Int32 { t.Helper(); return targetsRepoWith(t, targetsConfig) }

// targetsRepoWith is targetsRepo with config as .idem.yml.
func targetsRepoWith(t *testing.T, config string) *atomic.Int32 {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	work := filepath.Join(dir, "work")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", work},
		{"-C", work, "config", "user.email", "t@example.com"},
		{"-C", work, "config", "user.name", "t"},
		{"-C", work, "config", "commit.gpgsign", "false"},
		{"-C", work, "remote", "add", "origin", "https://github.com/o/r.git"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(work, ".idem.yml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-C", work, "add", ".idem.yml"}, {"-C", work, "commit", "-q", "-m", "config"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	posts := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			posts.Add(1)
		case r.URL.Path == "/repos/o/r":
			_, _ = w.Write([]byte(`{"owner":{"type":"User"}}`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GH_TOKEN", "t")
	t.Setenv("IDEM_GITHUB_API", srv.URL)
	t.Chdir(work)
	return posts
}

func TestPostDeployListsTheTargets(t *testing.T) {
	targetsRepo(t)
	var out, errOut bytes.Buffer
	if code := Execute([]string{"post-deploy"}, &out, &errOut); code != ExitOK {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if got := out.String(); got != "production\npreview\n" {
		t.Errorf("listed %q, want the targets in file order", got)
	}
}

func TestPostDeployUnknownTargetIsAUsageError(t *testing.T) {
	posts := targetsRepo(t)
	var out, errOut bytes.Buffer
	if code := Execute([]string{"post-deploy", "nope"}, &out, &errOut); code != ExitUsage {
		t.Fatalf("exit %d, want %d", code, ExitUsage)
	}
	if !strings.Contains(errOut.String(), "production, preview") {
		t.Errorf("stderr %q does not name the known targets", errOut.String())
	}
	if posts.Load() != 0 {
		t.Error("an unknown target posted")
	}
}

// --url accepts plain http (it is not checked like the config's url), but the guards still apply and nothing is
// posted.
func TestPostDeployURLIsStillGuarded(t *testing.T) {
	posts := targetsRepo(t)
	if err := os.WriteFile("stray.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := Execute([]string{"post-deploy", "preview", "--url", "http://localhost:1"}, &out, &errOut)
	if code != ExitUsage {
		t.Fatalf("exit %d, want %d\n%s%s", code, ExitUsage, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "uncommitted") || !strings.Contains(out.String(), "hint: see the runbook") {
		t.Errorf("output lacks the guard's message or the hint:\n%s%s", out.String(), errOut.String())
	}
	if posts.Load() != 0 {
		t.Errorf("%d posts, want none", posts.Load())
	}
}

// A comment wait lists and runs only with an author; without one the config is refused before anything runs, with
// what to add, whether the command lists the targets or runs one (with --url too).
func TestPostDeployCommentWaitNeedsAnAuthor(t *testing.T) {
	steps := func(wait string) string {
		return strings.Replace(targetsConfig, "steps: [{jobs: [e2e]}, {match: {run: 'true'}}]",
			"steps: [{wait: "+wait+"}, {jobs: [e2e]}, {match: {run: 'true'}}]", 1)
	}
	t.Run("with author", func(t *testing.T) {
		targetsRepoWith(t, steps(`{comment: "Preview (commit {sha7})", author: ["alpha-bot[bot]", beta]}`))
		var out, errOut bytes.Buffer
		if code := Execute([]string{"post-deploy"}, &out, &errOut); code != ExitOK {
			t.Fatalf("exit %d: %s", code, errOut.String())
		}
		if got := out.String(); got != "production\npreview\n" {
			t.Errorf("listed %q", got)
		}
	})
	for _, args := range [][]string{{"post-deploy"}, {"post-deploy", "preview"}, {"post-deploy", "preview", "--url", "http://localhost:1"}} {
		t.Run(strings.Join(args, " ")+" without author", func(t *testing.T) {
			posts := targetsRepoWith(t, steps(`{comment: "Preview (commit {sha7})"}`))
			var out, errOut bytes.Buffer
			if code := Execute(args, &out, &errOut); code != ExitUsage {
				t.Fatalf("exit %d, want %d\n%s%s", code, ExitUsage, out.String(), errOut.String())
			}
			msg := errOut.String()
			if !strings.Contains(msg, "post-deploy.preview.steps[0].wait.author: required with comment") ||
				!strings.Contains(msg, `author: "github-actions[bot]"`) {
				t.Errorf("stderr %q does not say what to add", msg)
			}
			if posts.Load() != 0 {
				t.Error("a refused config posted")
			}
		})
	}
}

// A health expect lists; one with a value that is not a plain scalar is refused with where and why.
func TestPostDeployHealthExpectIsValidated(t *testing.T) {
	health := func(expect string) string {
		return strings.Replace(targetsConfig, "steps: [{match: {run: 'true'}}, {jobs: [e2e]}]",
			"steps: [{match: {health: {path: /api/health, expect: "+expect+"}}}, {jobs: [e2e]}]", 1)
	}
	targetsRepoWith(t, health("{ok: true}"))
	var out, errOut bytes.Buffer
	if code := Execute([]string{"post-deploy"}, &out, &errOut); code != ExitOK || out.String() != "production\npreview\n" {
		t.Fatalf("exit %d, listed %q: %s", code, out.String(), errOut.String())
	}
	targetsRepoWith(t, health("{ok: [true]}"))
	out.Reset()
	errOut.Reset()
	if code := Execute([]string{"post-deploy", "production"}, &out, &errOut); code != ExitUsage {
		t.Fatalf("exit %d, want %d", code, ExitUsage)
	}
	if want := "post-deploy.production.steps[0].match.health.expect.ok: want true, false, a number or a string"; !strings.Contains(errOut.String(), want) {
		t.Errorf("stderr %q, want %q", errOut.String(), want)
	}
}

func TestPostDeployExitCodes(t *testing.T) {
	for exit, want := range map[int]int{0: ExitOK, 1: ExitFailed, 2: ExitUsage, 3: ExitRefused} {
		if got := exitCode(exit); got != want {
			t.Errorf("exit %d maps to %d, want %d", exit, got, want)
		}
	}
}
