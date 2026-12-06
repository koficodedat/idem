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

func busyboxConfig(platform, jobs string) string {
	return "version: 1\nimage:\n  ref: busybox\n  index: " + busyboxIndex + "\n  platforms:\n    " + platform + ": " + busyboxIndex +
		"\nlimits: {run: 2m, job: 1m}\njobs:\n" + jobs
}

func dockerPlatform(t *testing.T) string {
	out, err := exec.Command("docker", "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}").Output()
	if err != nil {
		t.Skip("docker not available")
	}
	return strings.TrimSpace(string(out))
}

func TestRepushSameTreeWithoutLiveJobsPasses(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(busyboxConfig(dockerPlatform(t), "  check: {steps: [{run: 'true'}]}\n")), 0o644)
	e.mustGit("add", ".idem.yml")
	e.mustGit("commit", "-q", "-m", "no live jobs")
	if out, err := e.git("push", "origin", "main"); err != nil {
		t.Fatalf("first push: %v\n%s", err, out)
	}
	e.mustGit("commit", "-q", "--amend", "-m", "reworded: same tree")
	out, err := e.git("push", "-f", "origin", "main")
	if err != nil || !strings.Contains(out, "reusing the pass") || !strings.Contains(out, "idem: passed") {
		t.Fatalf("re-push of the same tree: %v\n%s", err, out)
	}
	if gh.count() != 2 {
		t.Errorf("%d posts, want one per sha", gh.count())
	}
}

func TestPreconditionErrorsPostNothing(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	platform := dockerPlatform(t)
	other := "linux/amd64"
	if platform == other {
		other = "linux/arm64"
	}
	// Only the other platform is pinned: on this machine nothing can run.
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(busyboxConfig(other, "  check: {steps: [{run: 'true'}]}\n")), 0o644)
	e.mustGit("add", ".idem.yml")
	e.mustGit("commit", "-q", "-m", "other platform only")
	e.mustGit("push", "-q", "--no-verify", "origin", "main") // GitHub has the commit
	cmd := exec.Command(idemBin, "run")
	cmd.Dir, cmd.Env = e.work, append(os.Environ(), e.vars...)
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 {
		t.Fatalf("idem run: %v (want exit 2)\n%s", err, out)
	}
	if gh.count() != 0 {
		t.Errorf("a run that never started posted %v", gh.posts)
	}
	if runs, _ := e.store().Runs(e.mustGit("rev-parse", "HEAD")); len(runs) != 0 {
		t.Errorf("a run record was written for a run that never started")
	}
}

func TestNewBranchToAnEmptyRemoteScansTheWholeHistory(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(busyboxConfig(dockerPlatform(t), "  secrets: {live: true, uses: idem/secrets}\n")), 0o644)
	e.mustGit("add", ".idem.yml")
	e.mustGit("commit", "-q", "-m", "secrets only")
	empty := filepath.Join(t.TempDir(), "empty.git")
	exec.Command("git", "init", "-q", "--bare", "-b", "main", empty).Run()
	e.mustGit("remote", "add", "fresh", "https://github.com/o/fresh.git")
	e.mustGit("config", "url."+empty+".insteadOf", "https://github.com/o/fresh.git")
	if out, err := e.git("push", "fresh", "main"); err != nil || !strings.Contains(out, "✓ secrets") {
		t.Fatalf("push to an empty remote: %v\n%s", err, out)
	}
}

// Real Docker: a job whose container Docker refuses (the --cpus value idem 0.3.0 passed, injected by a docker
// wrapper first on PATH) never started. `idem run` on a commit GitHub has exits 2 as not tested, and posts and
// records nothing (design §7.1).
func TestDockerRefusingTheContainerIsNotTested(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	platform := dockerPlatform(t)
	real, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker not available")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = run ]; then\n  case \"$*\" in\n    *\" --name idem-\"*\"-boot-\"[0-9]*) shift; exec '" + real +
		"' run --cpus 1.5087000000000002 \"$@\" ;;\n  esac\nfi\nexec '" + real + "' \"$@\"\n"
	os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755)
	for i, v := range e.vars {
		if p, ok := strings.CutPrefix(v, "PATH="); ok {
			e.vars[i] = "PATH=" + dir + ":" + p
		}
	}
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(busyboxConfig(platform, "  boot: {steps: [{run: 'true'}]}\n")), 0o644)
	e.mustGit("commit", "-q", "-am", "boot")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	sha := e.mustGit("rev-parse", "HEAD")

	code, out := e.idemRun(schedulerOff)
	if code != 2 || !strings.Contains(out, "not tested: boot") || !strings.Contains(out, "value is too precise") {
		t.Fatalf("idem run exited %d, want 2 and not tested\n%s", code, out)
	}
	if gh.count() != 0 {
		t.Errorf("posted %v for a job that never started", gh.posts)
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 0 {
		t.Errorf("run records written: %+v", runs)
	}
}

// Real Docker: when the daemon cannot be reached as a job's container should start (`run` and `inspect` both fail,
// through a docker wrapper first on PATH), `idem run` exits 2 as not tested and posts and records nothing.
func TestUnreachableDaemonPostsNothing(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	platform := dockerPlatform(t)
	real, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker not available")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in\n  *\"idem-\"*\"-boot-\"[0-9]*) DOCKER_HOST=unix:///nonexistent.sock exec '" + real + "' \"$@\" ;;\nesac\nexec '" +
		real + "' \"$@\"\n"
	os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755)
	for i, v := range e.vars {
		if p, ok := strings.CutPrefix(v, "PATH="); ok {
			e.vars[i] = "PATH=" + dir + ":" + p
		}
	}
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(busyboxConfig(platform, "  boot: {steps: [{run: 'true'}]}\n")), 0o644)
	e.mustGit("commit", "-q", "-am", "boot")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	sha := e.mustGit("rev-parse", "HEAD")

	code, out := e.idemRun(schedulerOff)
	if code != 2 || !strings.Contains(out, "not tested: boot") {
		t.Fatalf("idem run exited %d, want 2 and not tested\n%s", code, out)
	}
	if gh.count() != 0 {
		t.Errorf("posted %v when the daemon could not be reached", gh.posts)
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 0 {
		t.Errorf("run records written: %+v", runs)
	}
}
