package worker

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/hub/api"
)

const digest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

const pinned = "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: " + digest + "\n  platforms: {linux/arm64: " + digest + "}\njobs: {a: {steps: [{run: 'true'}]}}\n"

// scripted is a docker client whose answers come from a shell script: `version` prints a platform (or fails when down),
// `image inspect` finds the image once the pull has made its marker, and `pull` runs pullBody.
func scripted(t *testing.T, down bool, pullBody string) *docker.CLI {
	t.Helper()
	dir := t.TempDir()
	version := "echo linux/arm64"
	if down {
		version = "echo 'Cannot connect to the Docker daemon' >&2; exit 1"
	}
	script := "#!/bin/sh\nmarker=" + filepath.Join(dir, "pulled") + "\necho \"$1\" >> " + filepath.Join(dir, "calls") + "\ncase \"$1\" in\n" +
		"version) " + version + ";;\n" +
		"image) test -f \"$marker\" && echo sha256:x || { echo 'Error: No such image' >&2; exit 1; };;\n" +
		"pull) " + pullBody + ";;\n" +
		"*) exit 2;;\nesac\n"
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &docker.CLI{Bin: bin, Host: "test"}
}

// appFor is an App over a repository whose commit holds config, with its docker client replaced.
func appFor(t *testing.T, config string, d *docker.CLI, v *recView) (*app.App, string, *progress) {
	t.Helper()
	dir, common, sha := gitRepo(t, map[string]string{".idem.yml": config})
	r, err := repoFor(runOf(common, dir, sha))
	if err != nil {
		t.Fatal(err)
	}
	p := newProgress(v, newTick().now)
	a := app.ForRepo(r, io.Discard, p, t.TempDir())
	a.Docker = d
	return a, sha, p
}

func newWorker(pull time.Duration) *Worker {
	return New(Options{StateDir: os.TempDir(), Docker: &docker.CLI{Host: "test"}, PullTimeout: pull})
}

func TestAPresentImageIsNotPulled(t *testing.T) {
	d := scripted(t, false, "echo pulled >&2; exit 9") // a pull would fail the test
	if err := os.WriteFile(filepath.Join(filepath.Dir(d.Bin), "pulled"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	v := &recView{}
	a, sha, p := appFor(t, pinned, d, v)
	if got := newWorker(time.Minute).prepare(context.Background(), a, sha, p); got != nil {
		t.Fatalf("verdict %+v", got)
	}
	if len(v.lines()) != 0 {
		t.Errorf("events for an image that was there: %v", v.lines())
	}
}

// Owner decision 7: the hub pulls a missing image itself, and says so while it does.
func TestAMissingImageIsPulledWithAProgressEvent(t *testing.T) {
	d := scripted(t, false, "touch \"$marker\"")
	v := &recView{}
	a, sha, p := appFor(t, pinned, d, v)
	if got := newWorker(time.Minute).prepare(context.Background(), a, sha, p); got != nil {
		t.Fatalf("verdict %+v", got)
	}
	if got := v.text(); !strings.Contains(got, "pulling image ghcr.io/o/r-ci@"+digest) {
		t.Errorf("events:\n%s", got)
	}
	if !a.Docker.HasImage(context.Background(), "ghcr.io/o/r-ci@"+digest) {
		t.Error("the image is still missing after the pull")
	}
}

// A pull that fails says why, and is worth a retry (the network may be back).
func TestAFailedPullIsNotTestedAndSaysWhy(t *testing.T) {
	d := scripted(t, false, "echo 'Error response from daemon: manifest unknown' >&2; exit 1")
	a, sha, p := appFor(t, pinned, d, &recView{})
	got := newWorker(time.Minute).prepare(context.Background(), a, sha, p)
	if got == nil || got.Kind != api.VerdictNotTested || got.Reason != "image-pull" || !strings.Contains(got.Detail, "manifest unknown") {
		t.Fatalf("verdict %+v", got)
	}
}

// The pull is bounded: a registry that never answers does not hold the run forever.
func TestAPullThatTakesTooLongIsStopped(t *testing.T) {
	d := scripted(t, false, "exec sleep 30")
	a, sha, p := appFor(t, pinned, d, &recView{})
	start := time.Now()
	got := newWorker(300*time.Millisecond).prepare(context.Background(), a, sha, p)
	if got == nil || got.Kind != api.VerdictNotTested || got.Reason != "image-pull" || !strings.Contains(got.Detail, "longer than") {
		t.Fatalf("verdict %+v", got)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("the pull ran for %v", time.Since(start))
	}
}

// Cancelling the run stops the pull.
func TestACancelledRunStopsThePull(t *testing.T) {
	d := scripted(t, false, "exec sleep 30")
	a, sha, p := appFor(t, pinned, d, &recView{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	start := time.Now()
	got := newWorker(time.Minute).prepare(ctx, a, sha, p)
	if got == nil || got.Reason != "interrupted" || time.Since(start) > 10*time.Second {
		t.Fatalf("verdict %+v after %v", got, time.Since(start))
	}
}

// calls counts how many times the scripted docker was run with sub as its first argument.
func calls(t *testing.T, d *docker.CLI, sub string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(d.Bin), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range strings.Fields(string(raw)) {
		if l == sub {
			n++
		}
	}
	return n
}

// Docker is asked for its platform once. A second question could fail, or be cut by a cancel, between the two, and
// that would read as a setup error (a final "error" verdict) for a machine that was only busy.
func TestPrepareAsksDockerForItsPlatformOnce(t *testing.T) {
	d := scripted(t, false, "touch \"$marker\"")
	a, sha, p := appFor(t, pinned, d, &recView{})
	if got := newWorker(time.Minute).prepare(context.Background(), a, sha, p); got != nil {
		t.Fatalf("verdict %+v", got)
	}
	if n := calls(t, d, "version"); n != 1 {
		t.Errorf("docker version ran %d times, want 1", n)
	}
}

// A run cancelled while Docker is asked for its platform is interrupted, never an error.
func TestACancelledRunDuringThePlatformQueryIsInterrupted(t *testing.T) {
	d := scripted(t, false, "exit 9")
	if err := os.WriteFile(d.Bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, sha, p := appFor(t, pinned, d, &recView{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	start := time.Now()
	got := newWorker(time.Minute).prepare(ctx, a, sha, p)
	if got == nil || got.Kind != api.VerdictNotTested || got.Reason != "interrupted" || time.Since(start) > 10*time.Second {
		t.Fatalf("verdict %+v after %v", got, time.Since(start))
	}
}

func TestDockerDownIsNotTestedBeforeAnythingIsPulled(t *testing.T) {
	a, sha, p := appFor(t, pinned, scripted(t, true, "exit 9"), &recView{})
	got := newWorker(time.Minute).prepare(context.Background(), a, sha, p)
	if got == nil || got.Kind != api.VerdictNotTested || got.Reason != "docker-down" {
		t.Fatalf("verdict %+v", got)
	}
}

func TestSetupErrorsAreErrors(t *testing.T) {
	for name, c := range map[string]struct{ config, reason string }{
		"unpinned": {"version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  inputs: {files: [.nvmrc]}\njobs: {a: {steps: [{run: 'true'}]}}\n", "not-pinned"},
		"too old":  {strings.Replace(pinned, "version: 1\n", "version: 1\nidem: 99.0.0\n", 1), "idem-too-old"},
		"no image": {strings.Replace(pinned, "linux/arm64", "linux/amd64", 1), "precondition"},
		"bad file": {"version: [", "precondition"},
	} {
		t.Run(name, func(t *testing.T) {
			a, sha, p := appFor(t, c.config, scripted(t, false, "exit 9"), &recView{})
			a.Version = "0.5.0"
			got := newWorker(time.Minute).prepare(context.Background(), a, sha, p)
			if got == nil || got.Kind != api.VerdictError || got.Reason != c.reason {
				t.Fatalf("verdict %+v, want error %s", got, c.reason)
			}
		})
	}
}
