package app

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/ui"
	"github.com/koficodedat/idem/internal/userconfig"
)

// hubRepo makes a git repository with the files committed and returns it with the commit.
func hubRepo(t *testing.T, files map[string]string) (*git.Repo, string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "t@example.com")
	run("config", "user.name", "t")
	run("config", "commit.gpgsign", "false")
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-q", "-m", "x")
	r, err := git.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return r, run("rev-parse", "HEAD")
}

const hubDigest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

const hubConfig = "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: " + hubDigest + "\n  platforms: {linux/arm64: " + hubDigest + "}\njobs: {a: {steps: [{run: 'true'}]}}\n"

// ForRepo builds an App for a repository that is already found, with its own output, view and state directory, and
// shares nothing with another App.
func TestForRepoGivesEachAppItsOwnOutputViewAndState(t *testing.T) {
	r, _ := hubRepo(t, map[string]string{".idem.yml": hubConfig})
	state := t.TempDir()
	var out1, out2 strings.Builder
	a := ForRepo(r, &out1, nil, state)
	b := ForRepo(r, &out2, ui.New(io.Discard), state)
	if a.Repo != r || a.StateDir != state || a.LockDir != filepath.Join(state, "locks") || a.Out != &out1 {
		t.Errorf("app %+v", a)
	}
	if a.View == nil || a.View == b.View || a.Out == b.Out || a.Docker == b.Docker {
		t.Error("two apps share a view, an output or a docker client")
	}
	if a.Docker.Host == "" || a.Docker.Host != b.Docker.Host {
		t.Errorf("docker hosts %q %q: one machine has one host id", a.Docker.Host, b.Docker.Host)
	}
	if a.Version == "" || a.Now == nil {
		t.Error("version or clock not set")
	}
}

// Open is ForRepo of the repository found at dir, with the default state directory.
func TestOpenStillUsesTheDefaultStateDir(t *testing.T) {
	r, _ := hubRepo(t, map[string]string{".idem.yml": hubConfig})
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a, err := Open(r.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if a.StateDir != StateDir() || a.LockDir != filepath.Join(StateDir(), "locks") {
		t.Errorf("state %q lock %q", a.StateDir, a.LockDir)
	}
}

// A sync run builds its monitor exactly as before; the hub's options turn queueing on and the queue limit off.
func TestRunMonitorFollowsTheRunOptions(t *testing.T) {
	r, _ := hubRepo(t, map[string]string{".idem.yml": hubConfig})
	a := ForRepo(r, io.Discard, nil, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := &config.Config{}
	m := a.runMonitor("R1", "abc", c, RunOptions{})
	if m.AdmitAlways || m.NoQueueLimit || m.Sha != "abc" || m.RunID != "R1" {
		t.Errorf("a sync run's monitor changed: %+v", m)
	}
	c.Limits.Queue = 3 * time.Minute
	if m := a.runMonitor("R1", "abc", c, RunOptions{}); m.Queue != 3*time.Minute {
		t.Errorf("limits.queue lost: %v", m.Queue)
	}
	m = a.runMonitor("R2", "abc", c, RunOptions{AdmitAlways: true, NoQueueLimit: true})
	if !m.AdmitAlways || !m.NoQueueLimit {
		t.Errorf("hub options not applied: %+v", m)
	}
	if m.HeavyGate != nil || a.runMonitor("R3", "abc", c, RunOptions{}).HeavyGate != nil {
		t.Error("a run without a gate got one")
	}
	g := testGate{}
	if m := a.runMonitor("R4", "abc", c, RunOptions{HeavyGate: g}); m.HeavyGate != g {
		t.Errorf("the hub's gate was not passed on: %v", m.HeavyGate)
	}
}

// Queueing is the hub's job (hub plan 4.6), so `scheduler: off` in the user config turns off only what a sync run would
// have: the hub's runs still take their turn for the heavy lane and wait for memory, as in observe, and set no container
// limits. A sync run in off stays off, and enforce is left as it is.
func TestAHubRunQueuesEvenWhenTheSchedulerIsOff(t *testing.T) {
	r, _ := hubRepo(t, map[string]string{".idem.yml": hubConfig})
	a := ForRepo(r, io.Discard, nil, t.TempDir())
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	if err := os.MkdirAll(filepath.Join(cfg, "idem"), 0o755); err != nil {
		t.Fatal(err)
	}
	setMode := func(mode string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cfg, "idem", "config.yml"), []byte("scheduler: "+mode+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := &config.Config{}
	hubOpts := RunOptions{AdmitAlways: true, NoQueueLimit: true}

	setMode("off")
	if m := a.runMonitor("S", "abc", c, RunOptions{}); m.Enabled() || m.Queueing() {
		t.Errorf("a sync run in off: enabled %v, queueing %v", m.Enabled(), m.Queueing())
	}
	m := a.runMonitor("H", "abc", c, hubOpts)
	if !m.Enabled() || !m.Queueing() || m.Enforcing() || m.Mode != userconfig.Observe {
		t.Errorf("a hub run in off: mode %s, enabled %v, queueing %v, enforcing %v; want observe that queues and sets no limits",
			m.Mode, m.Enabled(), m.Queueing(), m.Enforcing())
	}

	setMode("observe")
	if m := a.runMonitor("H", "abc", c, hubOpts); m.Mode != userconfig.Observe || !m.Queueing() {
		t.Errorf("a hub run in observe: mode %s, queueing %v", m.Mode, m.Queueing())
	}
	setMode("enforce")
	if m := a.runMonitor("H", "abc", c, hubOpts); m.Mode != userconfig.Enforce || !m.Enforcing() {
		t.Errorf("a hub run in enforce: mode %s", m.Mode)
	}
}

// A sync run has no hub lease; `idem run --native` passes one in through RunOptions.
func TestRunMonitorCarriesTheHostLease(t *testing.T) {
	r, _ := hubRepo(t, map[string]string{".idem.yml": hubConfig})
	a := ForRepo(r, io.Discard, nil, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := &config.Config{}
	if m := a.runMonitor("R1", "abc", c, RunOptions{}); m.Leaser != nil {
		t.Errorf("a run without a lease got one: %v", m.Leaser)
	}
	l := testLeaser{}
	if m := a.runMonitor("R2", "abc", c, RunOptions{Leaser: l}); m.Leaser != l {
		t.Errorf("the lease was not passed on: %v", m.Leaser)
	}
}

type testLeaser struct{}

func (testLeaser) Lease(context.Context, string, sched.Lane, int64, func(string)) (func(), error) {
	return func() {}, nil
}

type testGate struct{}

func (testGate) Turn(context.Context, string, func(string)) (func(), error) { return func() {}, nil }

// fakeDocker is a docker client that answers `version`, `image inspect` and `pull` from a script, so the image tests
// need no daemon. Its pull creates the marker that makes the image present.
func fakeDocker(t *testing.T, pullBody string) *docker.CLI {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nmarker=" + filepath.Join(dir, "pulled") + "\n" +
		"case \"$1\" in\n" +
		"version) echo linux/arm64;;\n" +
		"image) test -f \"$marker\" && echo sha256:x || { echo 'No such image' >&2; exit 1; };;\n" +
		"pull) " + pullBody + ";;\n" +
		"*) exit 2;;\nesac\n"
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &docker.CLI{Bin: bin, Host: "test"}
}

func TestGateImageRefNamesThePinnedImage(t *testing.T) {
	r, sha := hubRepo(t, map[string]string{".idem.yml": hubConfig})
	a := ForRepo(r, io.Discard, nil, t.TempDir())
	a.Docker = fakeDocker(t, "touch \"$marker\"")
	ref, err := a.GateImageRef(context.Background(), sha)
	if err != nil || ref != "ghcr.io/o/r-ci@"+hubDigest {
		t.Fatalf("ref %q err %v", ref, err)
	}
}

func TestGateImageRefRefusesAnUnpinnedImage(t *testing.T) {
	r, sha := hubRepo(t, map[string]string{".idem.yml": "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  inputs: {files: [.nvmrc]}\njobs: {a: {steps: [{run: 'true'}]}}\n"})
	a := ForRepo(r, io.Discard, nil, t.TempDir())
	a.Docker = fakeDocker(t, "touch \"$marker\"")
	if _, err := a.GateImageRef(context.Background(), sha); !errors.Is(err, runner.ErrNotPinned) {
		t.Errorf("err %v", err)
	}
}

// PullImage is still GateImageRef plus a pull of what is missing.
func TestPullImagePullsOnlyWhatIsMissing(t *testing.T) {
	r, sha := hubRepo(t, map[string]string{".idem.yml": hubConfig})
	a := ForRepo(r, io.Discard, nil, t.TempDir())
	a.Docker = fakeDocker(t, "touch \"$marker\"")
	for i := range 2 { // the second call finds the image and pulls nothing
		if ref, err := a.PullImage(context.Background(), sha, io.Discard); err != nil || ref != "ghcr.io/o/r-ci@"+hubDigest {
			t.Fatalf("call %d: %q %v", i, ref, err)
		}
	}
}

// RepairCI is repairCI that waits for the verify run: a run still in progress is waited for, not missed.
func TestRepairCIWaitsForTheVerifyRun(t *testing.T) {
	r, sha := hubRepo(t, map[string]string{".idem.yml": hubConfig, ".github/workflows/ci.yml": "uses: koficodedat/idem/verify@v1\n"})
	a, f, _ := newFakeRuns(t,
		[]github.Run{run(5, "pull_request", "in_progress", "")},
		[]github.Run{run(5, "pull_request", "completed", "failure")})
	a.Repo = r
	a.RepairCI(context.Background(), "o", "r", sha)
	if f.slept == 0 || len(f.reruns) != 1 {
		t.Errorf("slept %v, reruns %v: the run in progress was not waited for", f.slept, f.reruns)
	}
}
