package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
)

// These tests run a real `git push` through the committed hook scripts and the real idem binary, against a hub in
// this process. HOME and the state directory are scratch, so no real hub or launchd agent is ever touched.

// hubEnvFor registers the repo with the hub and points git's hooks at the hub in dir.
func (e *env) useHub(stateDir string) {
	e.t.Helper()
	e.vars = append(e.vars, "IDEM_STATE_DIR="+stateDir, "HOME="+e.t.TempDir())
	e.mustGit("config", "idem.hub", "true")
}

// pushOut runs git push and returns its output (hook messages come on stderr) and whether it succeeded.
func (e *env) pushOut(args ...string) (string, bool) {
	cmd := exec.Command("git", append([]string{"-C", e.work, "push"}, args...)...)
	cmd.Env = append(os.Environ(), e.vars...)
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

// remoteSha is the commit the remote holds for a branch, or "" when it has none.
func (e *env) remoteSha(branch string) string {
	out, err := exec.Command("git", "-C", e.remote, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (e *env) remoteHas(branch string) bool { return e.remoteSha(branch) != "" }

// shortDir is an empty scratch directory with a short path.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "ie2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestE2EBranchPushReturnsBeforeTheRunEndsAndTheCommitLands(t *testing.T) {
	e := setupEnv(t, nil, true)
	h := hubrig.Start(t, hubrig.Options{})
	e.useHub(h.Dir)
	e.mustGit("checkout", "-q", "-b", "feature-x")
	sha := e.commit("f")
	step, release := hold(sha, api.VerdictPass, "ok")
	defer close(release)
	h.Worker.On(sha, step)

	out, ok := e.pushOut("origin", "feature-x")
	if !ok {
		t.Fatalf("push failed:\n%s", out)
	}
	if !e.remoteHas("feature-x") {
		t.Error("the push did not land")
	}
	for _, want := range []string{"idem: started " + sha[:7] + " (feature-x)", "idem wait " + sha[:7]} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	runs := h.Runs()
	if len(runs) != 1 || runs[0].Outcome != api.OutcomeNone {
		t.Errorf("runs %+v: the run must still be going when the push returns", runs)
	}
	if _, err := os.Stat(filepath.Join(e.mustGit("rev-parse", "--path-format=absolute", "--git-common-dir"), "idem", "runs", sha)); err != nil {
		t.Errorf("the runs directory the reference-transaction hook looks for: %v", err)
	}
}

func TestE2EARefusedPushLeavesNothingOnTheRemote(t *testing.T) {
	e := setupEnv(t, nil, true)
	h := hubrig.Start(t, hubrig.Options{Validator: refuser{".idem.yml at abc1234: nothing to run"}})
	e.useHub(h.Dir)
	e.mustGit("checkout", "-q", "-b", "feature-x")
	e.commit("f")
	out, ok := e.pushOut("origin", "feature-x")
	if ok || e.remoteHas("feature-x") {
		t.Errorf("a refused push must fail and send nothing (ok=%v):\n%s", ok, out)
	}
	if !strings.Contains(out, "idem: .idem.yml at abc1234: nothing to run; the push is cancelled (nothing ran)") {
		t.Errorf("output:\n%s", out)
	}
}

func TestE2EWithNoHubThePushIsCancelled(t *testing.T) {
	e := setupEnv(t, nil, true)
	e.useHub(shortDir(t)) // an empty state directory: no socket
	e.mustGit("checkout", "-q", "-b", "feature-x")
	e.commit("f")
	out, ok := e.pushOut("origin", "feature-x")
	if ok || e.remoteHas("feature-x") {
		t.Errorf("a push with no hub must be cancelled (ok=%v):\n%s", ok, out)
	}
	if !strings.Contains(out, "idem hub start") || !strings.Contains(out, "IDEM_SYNC=1 git push") {
		t.Errorf("output:\n%s", out)
	}
}

func TestE2EHeldPushToMainWaitsAndExitsWithTheVerdict(t *testing.T) {
	e := setupEnv(t, nil, true)
	h := hubrig.Start(t, hubrig.Options{})
	e.useHub(h.Dir)
	sha := e.commit("m")
	h.Worker.On(sha, hubtest.Fail("failed: e2e"))
	out, ok := e.pushOut("origin", "main")
	if ok || e.remoteSha("main") == sha {
		t.Errorf("a failed held push must be cancelled (ok=%v):\n%s", ok, out)
	}
	if !strings.Contains(out, "idem: FAILED "+sha[:7]+": failed: e2e") {
		t.Errorf("output:\n%s", out)
	}
}

func TestE2ELandingTheCommitNudgesTheHub(t *testing.T) {
	e := setupEnv(t, nil, true)
	sock, got := landedHub(t, 0)
	e.useHub(filepath.Dir(sock))
	sha := e.commit("n")
	common := e.mustGit("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err := os.MkdirAll(filepath.Join(common, "idem", "runs", sha), 0o755); err != nil {
		t.Fatal(err)
	}
	// --no-verify skips pre-push; reference-transaction still runs and is what nudges.
	if out, err := e.git("push", "-q", "--no-verify", "origin", "main"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	select {
	case req := <-got:
		if req.Sha != sha || req.Remote != "origin" {
			t.Errorf("nudge %+v", req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the committed hook script never nudged the hub")
	}
}
