//go:build docker

package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/ui"
)

const busyboxIndex = "sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

func fixtureRepo(t *testing.T, files map[string]string) (*git.Repo, string, string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "t@example.com")
	run("config", "user.name", "t")
	run("config", "commit.gpgsign", "false")
	for p, c := range files {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o755)
		os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644)
	}
	run("add", "-A")
	run("commit", "-q", "-m", "x")
	r, err := git.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	sha, _ := r.Head()
	tree, _ := r.Tree(sha)
	return r, sha, tree
}

func setup(t *testing.T, jobs string) (Options, *bytes.Buffer) {
	t.Helper()
	ctx := context.Background()
	d := &docker.CLI{Host: "idem-runner-test-" + strings.ReplaceAll(t.Name(), "/", "-")}
	if !d.HasImage(ctx, "busybox@"+busyboxIndex) {
		if err := d.Pull(ctx, "busybox@"+busyboxIndex, os.Stderr); err != nil {
			t.Fatal(err)
		}
	}
	platform, err := d.ServerPlatform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse([]byte("version: 1\nimage:\n  ref: busybox\n  index: " + busyboxIndex +
		"\n  platforms: {" + platform + ": " + busyboxIndex + "}\nlimits: {run: 2m, job: 1m}\njobs:\n" + jobs))
	if err != nil {
		t.Fatal(err)
	}
	r, sha, tree := fixtureRepo(t, map[string]string{"src/in.txt": "hello\n", "README": "x"})
	var out bytes.Buffer
	t.Cleanup(func() { _, _ = d.Reap(context.Background(), func(int) bool { return false }) })
	return Options{
		Repo: r, Config: c, Sha: sha, Tree: tree, Docker: d, View: &ui.Plain{W: &out},
		RunID:   "t" + time.Now().Format("150405000000"),
		LockDir: t.TempDir(), LogDir: t.TempDir(),
		Alive: func(h lock.Holder) bool { return docker.PIDAlive(h.PID) },
	}, &out
}

func leftovers(t *testing.T, d *docker.CLI, runID string) string {
	out, _ := exec.Command("docker", "ps", "-a", "-q", "--filter", "label="+docker.LabelRun+"="+runID).Output()
	vols, _ := exec.Command("docker", "volume", "ls", "-q", "--filter", "label="+docker.LabelRun+"="+runID).Output()
	return strings.TrimSpace(string(out) + string(vols))
}

const dag = `
  prep:
    steps:
      - run: cat src/in.txt && test "$IDEM" = 1 && test -n "$IDEM_TREE" && mkdir -p dist && cp src/in.txt dist/out.txt
  build:
    needs: [prep]
    outputs: [dist/]
    steps:
      - run: test -f dist/out.txt
      - run: echo second step
  broken:
    needs: [prep]
    steps:
      - run: echo going down; exit 3
  after-broken:
    needs: [broken]
    steps:
      - run: echo never
  offline:
    steps:
      - run: if wget -q -T 3 -O /dev/null http://1.1.1.1; then echo ONLINE; exit 1; fi; ip -o addr | grep -q idem0
  check-live:
    live: true
    needs: [prep]
    steps:
      - run: test -f dist/out.txt
`

func TestFullRun(t *testing.T) {
	o, out := setup(t, dag)
	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	byName := map[string]JobResult{}
	for _, j := range append(res.Jobs, res.Live...) {
		byName[j.Name] = j
	}
	for name, want := range map[string]string{"prep": "ok", "build": "ok", "broken": "fail", "after-broken": "skipped", "offline": "ok", "check-live": "ok"} {
		j := byName[name]
		got := "fail"
		switch {
		case j.Skipped:
			got = "skipped"
		case j.OK:
			got = "ok"
		}
		if got != want {
			t.Errorf("%s = %s (%s), want %s\n%s", name, got, j.Reason, want, out)
		}
	}
	if res.OK {
		t.Error("run with a failed job reported OK")
	}
	if got := byName["broken"].Reason; got != "exit code 3" {
		t.Errorf("broken reason %q", got)
	}
	if !strings.Contains(out.String(), "going down") || !strings.Contains(out.String(), "log: ") {
		t.Errorf("failure log tail missing:\n%s", out)
	}
	if len(res.Live) != 1 || res.Live[0].Name != "check-live" {
		t.Errorf("live = %+v", res.Live)
	}

	// The container checksum equals the Go checksum of the same files.
	h := byName["build"].Outputs["dist/"]
	ref := t.TempDir()
	os.MkdirAll(filepath.Join(ref, "dist"), 0o755)
	os.WriteFile(filepath.Join(ref, "dist", "out.txt"), []byte("hello\n"), 0o644)
	native, _ := hashOutputsNative(ref, []string{"dist/"})
	if h == "" || h != native["dist/"] {
		t.Errorf("container checksum %q, native %q", h, native["dist/"])
	}
	if left := leftovers(t, o.Docker, o.RunID); left != "" {
		t.Errorf("containers or volumes left after the run: %s", left)
	}
}

func TestReuseRunsOnlyLiveAndItsNeeds(t *testing.T) {
	o, out := setup(t, dag)
	o.Mode = plan.Reuse
	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, j := range append(res.Jobs, res.Live...) {
		names = append(names, j.Name)
	}
	if strings.Join(names, ",") != "prep,check-live" || !res.OK || !res.Reuse {
		t.Errorf("ran %v ok=%v\n%s", names, res.OK, out)
	}
}

func TestCancelLeavesNothing(t *testing.T) {
	o, _ := setup(t, "  slow: {steps: [{run: sleep 60}]}\n")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(3 * time.Second); cancel() }()
	start := time.Now()
	res, err := Run(ctx, o)
	if err == nil || res == nil || res.OK {
		t.Fatalf("cancelled run: %+v %v", res, err)
	}
	if time.Since(start) > 40*time.Second {
		t.Errorf("cancel took %s", time.Since(start))
	}
	if left := leftovers(t, o.Docker, o.RunID); left != "" {
		t.Errorf("left after cancel: %s", left)
	}
}

func TestJobTimeout(t *testing.T) {
	o, _ := setup(t, "  slow: {timeout: 2s, steps: [{run: sleep 30}]}\n  next: {needs: [slow], steps: [{run: 'true'}]}\n")
	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Jobs[0].OK || !strings.Contains(res.Jobs[0].Reason, "timed out after 2s") || !res.Jobs[1].Skipped {
		t.Errorf("%+v", res.Jobs)
	}
}

func TestInputsChangedRunsNothing(t *testing.T) {
	o, _ := setup(t, "  a: {steps: [{run: 'true'}]}\n")
	o.Config.Image.Inputs = config.Inputs{Files: []string{"README"}}
	o.Config.Image.InputsHash = "sha256:" + strings.Repeat("0", 64)
	_, err := Run(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "image inputs changed") {
		t.Fatalf("err %v", err)
	}
	if left := leftovers(t, o.Docker, o.RunID); left != "" {
		t.Errorf("left: %s", left)
	}
}

func TestExclusiveJobsTakeTheLock(t *testing.T) {
	o, _ := setup(t, "  e2e: {exclusive: e2e, steps: [{run: 'true'}]}\n")
	holder := lock.Holder{PID: os.Getpid(), RunID: "someone-else", Repo: "other", Sha: "1234567"}
	release, err := lock.Acquire(context.Background(), o.LockDir, "e2e", holder, o.Alive, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(2 * time.Second); release() }()
	start := time.Now()
	res, err := Run(context.Background(), o)
	if err != nil || !res.OK || time.Since(start) < 2*time.Second {
		t.Fatalf("ok=%v err=%v after %s", res != nil && res.OK, err, time.Since(start))
	}
}

func TestNativeMode(t *testing.T) {
	o, _ := setup(t, "  a: {outputs: [src/], steps: [{run: 'test \"$IDEM\" = 1 && test -f src/in.txt'}]}\n")
	o.Native = true
	res, err := Run(context.Background(), o)
	if err != nil || !res.OK || !res.Native {
		t.Fatalf("%+v %v", res, err)
	}
	native, _ := hashOutputsNative(o.Repo.Dir, []string{"src/"})
	if res.Jobs[0].Outputs["src/"] != native["src/"] {
		t.Errorf("native outputs %v", res.Jobs[0].Outputs)
	}
}

func TestOutputsAgreeOnARichTree(t *testing.T) {
	ctx := context.Background()
	o, out := setup(t, "  noop: {outputs: [tree/], steps: [{run: 'true'}]}\n")
	// A committed tree with nesting, spaces, a leading dash, an executable and in-tree symlinks.
	r, sha, tr := fixtureRepo(t, map[string]string{
		"tree/a.txt": "a\n", "tree/sub dir/b c.txt": "b\n", "tree/-dash": "d\n", "tree/x/y/z.js": "z\n", "tree/run.sh": "#!/bin/sh\n",
	})
	os.Chmod(filepath.Join(r.Dir, "tree/run.sh"), 0o755)
	os.Symlink("a.txt", filepath.Join(r.Dir, "tree/link"))
	exec.Command("git", "-C", r.Dir, "add", "-A").Run()
	exec.Command("git", "-C", r.Dir, "commit", "-q", "-m", "rich").Run()
	sha, _ = r.Head()
	tr, _ = r.Tree(sha)
	o.Repo, o.Sha, o.Tree = r, sha, tr
	res, err := Run(ctx, o)
	if err != nil || !res.OK {
		t.Fatalf("%v %+v\n%s", err, res, out)
	}
	native, err := hashOutputsNative(r.Dir, []string{"tree/"})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Jobs[0].Outputs["tree/"]; got != native["tree/"] {
		t.Errorf("container %s, native %s", got, native["tree/"])
	}
}

func TestNativeTimeoutKillsTheWholeGroup(t *testing.T) {
	o, _ := setup(t, "  slow: {timeout: 2s, steps: [{run: 'sleep 4711 | cat'}]}\n")
	o.Native = true
	res, err := Run(context.Background(), o)
	if err != nil || res.Jobs[0].OK {
		t.Fatalf("%+v %v", res, err)
	}
	if out, _ := exec.Command("pgrep", "-f", "sleep 4711").Output(); strings.TrimSpace(string(out)) != "" {
		t.Errorf("step's children still running after the timeout: pids %s", out)
		exec.Command("pkill", "-f", "sleep 4711").Run()
	}
}

func TestArtifactsKeptWhenAnEarlyStepFails(t *testing.T) {
	o, out := setup(t, "  e2e:\n    artifacts: [report/, nested/report/]\n    steps:\n      - run: mkdir -p report nested/report && echo r > report/index.html && echo n > nested/report/index.html && exit 1\n      - run: echo never\n")
	res, err := Run(context.Background(), o)
	if err != nil || res.Jobs[0].OK {
		t.Fatalf("%+v %v", res, err)
	}
	for _, p := range []string{"artifacts/e2e/report/index.html", "artifacts/e2e/nested/report/index.html"} {
		if _, err := os.Stat(filepath.Join(o.LogDir, p)); err != nil {
			t.Errorf("%s missing: %v\n%s", p, err, out)
		}
	}
}

func TestParallelLimitAndLiveLast(t *testing.T) {
	o, out := setup(t, `
  a: {steps: [{run: 'touch a.running; sleep 1; rm a.running; touch a.done'}]}
  b: {steps: [{run: 'test ! -e a.running && touch b.done'}]}
  live: {live: true, steps: [{run: 'test -e a.done && test -e b.done'}]}
`)
	o.Parallel = 1
	res, err := Run(context.Background(), o)
	if err != nil || !res.OK {
		t.Fatalf("%+v %v\n%s", res, err, out)
	}
}

func TestNonRootImageOwnsItsWorkspace(t *testing.T) {
	o, out := setup(t, "  write: {steps: [{run: 'id -u && touch new-file && mkdir -p node_modules/x && test -w src/in.txt'}]}\n")
	img := "idem-test-nonroot:" + o.RunID
	build := exec.Command("docker", "build", "-q", "-t", img, "-")
	build.Stdin = strings.NewReader("FROM busybox@" + busyboxIndex + "\nUSER 1000:1000\n")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", img).Run() })
	// Point the config at the local image by its id (a digest reference to an unpushed image isn't possible).
	id, err := exec.Command("docker", "image", "inspect", "--format", "{{.Id}}", img).Output()
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	// A local image is addressable as <name>@<image id> once it carries that name.
	o.Config.Image.Ref = "idem-test-nonroot"
	for p := range o.Config.Image.Platforms {
		o.Config.Image.Platforms[p] = strings.TrimSpace(string(id))
	}
	if !o.Docker.HasImage(context.Background(), "idem-test-nonroot@"+strings.TrimSpace(string(id))) {
		t.Fatalf("the test image isn't addressable as idem-test-nonroot@%s", strings.TrimSpace(string(id)))
	}
	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if !res.OK {
		t.Fatalf("a non-root job couldn't write its workspace:\n%s", out)
	}
	if !strings.Contains(out.String(), "1000") && !strings.Contains(readLog(t, o.LogDir, "write"), "1000") {
		t.Errorf("job didn't run as uid 1000")
	}
}

func readLog(t *testing.T, dir, job string) string {
	b, _ := os.ReadFile(filepath.Join(dir, job+".log"))
	return string(b)
}

// A container job in enforce sees IDEM_CPUS from its grant: 0.85 cores on a one-core machine is "1" (design §4.8.4).
func TestContainerSeesIdemCPUsFromItsGrant(t *testing.T) {
	o, _ := setup(t, "  unit:\n    weight: {cpu: 1, mem: 64m}\n    steps: [{run: 'echo \"cpus=${IDEM_CPUS-unset}\"'}]\n")
	mon, _ := enforceMon(t, func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 1, Mem: 32 << 30}, VMCap: sched.Pool{CPU: 1, Mem: 16 << 30}, MemPressure: 2}, nil
	}, 30*time.Second)
	defer mon.Finish(load.RunEnd{OK: true})
	o.Monitor = mon
	res, err := Run(context.Background(), o)
	if err != nil || !res.OK {
		t.Fatalf("%v %+v", err, res)
	}
	b, _ := os.ReadFile(res.Jobs[0].LogPath)
	if !strings.Contains(string(b), "cpus=1\n") {
		t.Errorf("log:\n%s", b)
	}
	if a, _ := mon.Admission("unit"); a.Grant.CPU < 0.85-1e-9 || a.Grant.CPU > 0.85+1e-9 || !a.Limited {
		t.Errorf("fixture: %+v", a)
	}
}
