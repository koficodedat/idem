//go:build docker

package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/docker"
)

// runContainers lists the containers, running or not, that carry the run label of one of sha's runs (found from its
// logs directory): what a run left behind.
func runContainers(t *testing.T, e *env, sha string) []string {
	t.Helper()
	logs := filepath.Join(e.store().Dir, "logs", sha)
	runs, _ := os.ReadDir(logs)
	var left []string
	for _, r := range runs {
		out, err := exec.Command("docker", "ps", "-a", "--filter", "label="+docker.LabelRun+"="+r.Name(), "--format", "{{.Names}}").Output()
		if err != nil {
			t.Fatal(err)
		}
		left = append(left, strings.Fields(string(out))...)
	}
	return left
}

// Real Docker: a container that sleeps past its job's 2 s timeout ends the run not tested (design §7.1): `idem run`
// exits 3 and names the job and the machine, posts nothing although GitHub has the commit, writes no run or pass
// record, and leaves no container.
func TestRealContainerPastItsTimeoutIsNotTested(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(busyboxConfig(dockerPlatform(t), "  sleepy: {timeout: 2s, steps: [{run: 'sleep 30'}]}\n")), 0o644)
	e.mustGit("commit", "-q", "-am", "sleepy")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	sha := e.mustGit("rev-parse", "HEAD")

	code, out := e.idemRun("scheduler: observe\n")
	if code != 3 || !strings.Contains(out, "not tested: too slow on this machine: sleepy reached its 2s timeout, ran 2") || strings.Contains(out, "FAILED") {
		t.Fatalf("idem run exited %d, want 3 and not tested\n%s", code, out)
	}
	if gh.count() != 0 {
		t.Errorf("posted %v for a run that tested nothing", gh.posts)
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 0 {
		t.Errorf("run records written: %+v", runs)
	}
	if p := e.store().ReadPass(sha); p != nil {
		t.Errorf("pass record written: %+v", p)
	}
	if left := runContainers(t, e, sha); len(left) != 0 {
		t.Errorf("containers left behind: %v", left)
	}
}

// Real Docker: a step that exits non-zero before its timeout is the job's own failure, posted and recorded as before.
func TestRealStepFailingBeforeItsTimeoutIsAFailure(t *testing.T) {
	gh := newFakeGitHub(t)
	e := setupEnv(t, gh, true)
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(busyboxConfig(dockerPlatform(t), "  quick: {timeout: 20s, steps: [{run: 'sleep 1; exit 4'}]}\n")), 0o644)
	e.mustGit("commit", "-q", "-am", "quick")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	sha := e.mustGit("rev-parse", "HEAD")

	code, out := e.idemRun("scheduler: observe\n")
	if code != 1 || !strings.Contains(out, "FAILED") || strings.Contains(out, "not tested") {
		t.Fatalf("idem run exited %d, want 1\n%s", code, out)
	}
	if gh.count() != 1 || gh.posts[0]["state"] != "failure" || !strings.HasSuffix(gh.posts[0]["description"], "failed: quick") {
		t.Errorf("posts %v", gh.posts)
	}
	if runs, _ := e.store().Runs(sha); len(runs) != 1 || runs[0].OK {
		t.Errorf("run records %+v", runs)
	}
	if left := runContainers(t, e, sha); len(left) != 0 {
		t.Errorf("containers left behind: %v", left)
	}
}
