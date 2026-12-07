//go:build docker

package runner

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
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

// A light container job in enforce sees IDEM_CPUS: a cap of 0.85 cores on a one-core machine is "1", the least
// (design §4.8.4). It runs under no CPU limit.
func TestContainerSeesIdemCPUs(t *testing.T) {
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
	if a, _ := mon.Admission("unit"); a.Lane != sched.Light || a.IdemCPUs != 1 || a.Quota != 0 {
		t.Errorf("fixture: %+v", a)
	}
}

// dockerCPUs is the Docker VM's CPU count; the scheduler tests skip below four.
func dockerCPUs(t *testing.T) int {
	t.Helper()
	b, err := exec.Command("docker", "info", "-f", "{{.NCPU}}").Output()
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 4 {
		t.Skipf("the Docker VM has %q CPUs; need at least 4", strings.TrimSpace(string(b)))
	}
	return n
}

// otherLoadMon is an enforce monitor on a fake machine of n cores and 16 GiB where other processes use other.
func otherLoadMon(t *testing.T, n int, other sched.Pool, queue time.Duration) (*load.Monitor, string) {
	t.Helper()
	take := func(context.Context) (sched.Sample, error) { return otherLoadSample(n, other), nil }
	return enforceMon(t, take, queue)
}

func otherLoadSample(n int, other sched.Pool) sched.Sample {
	cap := sched.Pool{CPU: float64(n), Mem: 16 << 30}
	return sched.Sample{HostCap: cap, VMCap: cap, Host: other, MemPressure: 2}
}

func removeKept(t *testing.T, runID string) {
	t.Helper()
	ids, _ := exec.Command("docker", "ps", "-a", "-q", "--filter", "label="+docker.LabelRun+"="+runID).Output()
	if f := strings.Fields(string(ids)); len(f) > 0 {
		exec.Command("docker", append([]string{"rm", "-f", "-v"}, f...)...).Run()
	}
	vols, _ := exec.Command("docker", "volume", "ls", "-q", "--filter", "label="+docker.LabelRun+"="+runID).Output()
	if f := strings.Fields(string(vols)); len(f) > 0 {
		exec.Command("docker", append([]string{"volume", "rm", "-f"}, f...)...).Run()
	}
}

// A heavy container really runs under its quota (85% of the VM's CPUs), --cpu-shares 512 and 125% of its memory;
// its IDEM_CPUS is the cap less the other load; the metrics line agrees (design §4.8.4, §4.8.9). Nothing is said at
// its start.
func TestHeavyContainerRunsUnderItsQuota(t *testing.T) {
	n := dockerCPUs(t)
	other := sched.Pool{CPU: 1.5}
	quota := sched.HeavyQuota(float64(n), 85)
	cpus := sched.IdemCPUs(otherLoadSample(n, other), nil, 85)
	o, out := setup(t, "  unit:\n    heavy: true\n    weight: {mem: 512m}\n    steps: [{run: 'echo IDEM_CPUS=$IDEM_CPUS'}]\n"+
		"  lite:\n    weight: {mem: 128m}\n    steps: [{run: 'true'}]\n")
	mon, dir := otherLoadMon(t, n, other, 20*time.Second)
	o.Monitor, o.Keep = mon, true
	t.Cleanup(func() { removeKept(t, o.RunID) })
	res, err := Run(context.Background(), o)
	mon.Finish(load.RunEnd{OK: err == nil && res.OK})
	if err != nil || !res.OK {
		t.Fatalf("%v %+v\n%s", err, res, out)
	}
	// A light job's container has no CPU quota and Docker's default weight.
	if names := containersOf(t, o.RunID, "idem-"+o.RunID+"-lite-"); len(names) != 1 {
		t.Fatalf("the light job's containers: %v", names)
	} else if nano, shares, _ := inspectLimits(t, names[0]); nano != 0 || shares != 0 {
		t.Errorf("light job: NanoCpus %v CpuShares %d, want 0 0", nano, shares)
	}
	names := containersOf(t, o.RunID, "idem-"+o.RunID+"-unit-")
	if len(names) != 1 {
		t.Fatalf("the heavy job's containers: %v", names)
	}
	nano, shares, mem := inspectLimits(t, names[0])
	if math.Abs(nano-quota*1e9) > 1e7 {
		t.Errorf("NanoCpus = %v, want %v (quota %.2f)", nano, quota*1e9, quota)
	}
	if shares != sched.HeavyShares {
		t.Errorf("CpuShares = %d, want %d", shares, sched.HeavyShares)
	}
	if want := int64(1.25 * 512 << 20); mem != want {
		t.Errorf("Memory = %d, want %d", mem, want)
	}
	if want := fmt.Sprintf("IDEM_CPUS=%d\n", cpus); !strings.Contains(readLog(t, o.LogDir, "unit"), want) {
		t.Errorf("log lacks %q:\n%s", want, readLog(t, o.LogDir, "unit"))
	}
	if strings.Contains(out.String(), "started with") {
		t.Errorf("a reduced-start line:\n%s", out)
	}
	lines, _ := metrics.Read(dir+"/metrics", time.Now().Add(-time.Hour))
	found := false
	for _, l := range lines {
		if l.Kind == metrics.KindJob && l.Job == "unit" {
			found = true
			if l.Lane != "heavy" || l.GrantCPU != quota || l.IdemCPUs != cpus {
				t.Errorf("metrics lane %q grant %v IDEM_CPUS %d, want heavy %v %d", l.Lane, l.GrantCPU, l.IdemCPUs, quota, cpus)
			}
		}
	}
	if !found {
		t.Errorf("no job metrics line: %+v", lines)
	}
}

// Other memory that leaves less than the job's ask keeps the job waiting until limits.queue, then the run is
// refused and the job never started: no container exists for it (design §4.8.3).
func TestNoRoomForTheMemoryIsMachineBusy(t *testing.T) {
	n := dockerCPUs(t)
	o, out := setup(t, "  unit:\n    weight: {mem: 4g}\n    steps: [{run: 'true'}]\n")
	mon, _ := otherLoadMon(t, n, sched.Pool{Mem: 12 << 30}, 2*time.Second) // 13.6 GiB under the ceiling, 12 used
	o.Monitor, o.Keep = mon, true
	t.Cleanup(func() { removeKept(t, o.RunID) })
	res, err := Run(context.Background(), o)
	mon.Finish(load.RunEnd{OK: false})
	if !load.IsRefusal(err) {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if res == nil || len(res.Jobs) != 1 || !res.Jobs[0].NotStarted {
		t.Fatalf("job not marked not started: %+v", res)
	}
	// The run's shared network holder may exist; no container may carry the job's name.
	all, err := exec.Command("docker", "ps", "-a", "-q", "--filter", "label="+docker.LabelRun+"="+o.RunID).Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	if strings.TrimSpace(string(all)) == "" {
		t.Fatal("the run-label listing is empty: it should hold the network holder, so the filter below is shown to see containers")
	}
	ids, err := exec.Command("docker", "ps", "-a", "-q", "--filter", "name=idem-"+o.RunID+"-unit-").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	if s := strings.TrimSpace(string(ids)); s != "" {
		t.Errorf("a container exists for a job that never started: %s", s)
	}
}

// A learned CPU ask limits nothing since 0.4: a light job with a history of 1.5087 cores (a raw float from docker
// stats' 150.87%) runs under no --cpus and Docker's default CPU weight, and gets IDEM_CPUS (design §4.8.4).
func TestLearnedCPUAskLimitsNothing(t *testing.T) {
	n := dockerCPUs(t)
	o, out := setup(t, "  unit:\n    steps: [{run: 'echo IDEM_CPUS=$IDEM_CPUS'}]\n")
	mon, _ := otherLoadMon(t, n, sched.Pool{}, 20*time.Second)
	percent := 150.87
	ask := percent / 100
	if got := strconv.FormatFloat(ask, 'f', -1, 64); got != "1.5087000000000002" {
		t.Fatalf("fixture: the ask is %s", got)
	}
	now := time.Now()
	for i := range 10 {
		l := metrics.Line{Kind: metrics.KindJob, Repo: mon.Repo, Job: "unit", Mode: "enforce", Outcome: sched.OutcomePass,
			PeakCPU: ask, CPUMean: ask, CPUP90: ask, PeakMem: 64 << 20, At: now.Add(-time.Duration(i+1) * time.Minute)}
		if err := metrics.Append(mon.MetricsDir, l, now); err != nil {
			t.Fatal(err)
		}
	}
	o.Monitor, o.Keep = mon, true
	t.Cleanup(func() { removeKept(t, o.RunID) })
	res, err := Run(context.Background(), o)
	mon.Finish(load.RunEnd{OK: err == nil && res.OK})
	if err != nil || !res.OK {
		t.Fatalf("%v %+v\n%s\n%s", err, res, out, readLog(t, o.LogDir, "unit"))
	}
	if a, _ := mon.Admission("unit"); a.Ask.CPU != 0 || a.Lane != sched.Light || a.Quota != 0 {
		t.Fatalf("fixture: admitted %+v, want ask CPU 0 (no CPU ask since 0.4), light", a)
	}
	ids, err := exec.Command("docker", "ps", "-a", "-q", "--filter", "name=idem-"+o.RunID+"-unit-").Output()
	if err != nil || len(strings.Fields(string(ids))) == 0 {
		t.Fatalf("no kept container for unit: %v", err)
	}
	insp, err := exec.Command("docker", "inspect", "-f", "{{.HostConfig.NanoCpus}} {{.HostConfig.CpuShares}}", strings.Fields(string(ids))[0]).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(insp)); got != "0 0" {
		t.Errorf("NanoCpus CpuShares = %s, want 0 0", got)
	}
	want := fmt.Sprintf("IDEM_CPUS=%d\n", sched.IdemCPUs(otherLoadSample(n, sched.Pool{}), nil, 85))
	if !strings.Contains(readLog(t, o.LogDir, "unit"), want) {
		t.Errorf("log lacks %q:\n%s", want, readLog(t, o.LogDir, "unit"))
	}
}

// injectingDocker is the real docker, except that the containers of job "boot" get the --cpus value idem 0.3.0
// passed, which Docker refuses before the container exists.
func injectingDocker(t *testing.T, d *docker.CLI) {
	t.Helper()
	real, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker not available")
	}
	bin := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\nif [ \"$1\" = run ]; then\n  case \"$*\" in\n    *\" --name idem-\"*\"-boot-\"[0-9]*) shift; exec '" + real +
		"' run --cpus 1.5087000000000002 \"$@\" ;;\n  esac\nfi\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d.Bin = bin
}

// Real Docker: a job whose container Docker refused never started and is not tested; a job whose step exits 127 in
// a container that started is a failure. Alone, the refused job makes the run not tested (design §7.1).
func TestDockerStartFailureThroughTheRunner(t *testing.T) {
	const jobs = "  boot: {steps: [{run: 'true'}]}\n  step: {steps: [{run: nosuch-command}]}\n"
	order := []string{"boot", "step"}
	o, out := setup(t, jobs)
	injectingDocker(t, o.Docker)
	res, err := Run(context.Background(), o)
	if err != nil || res.OK {
		t.Fatalf("%v %+v\n%s", err, res, out)
	}
	if got := res.Failed(order); strings.Join(got, ",") != "step" {
		t.Errorf("Failed = %v, want step\n%s", got, out)
	}
	for _, j := range res.Jobs {
		switch j.Name {
		case "boot":
			if !j.StartFailed || !j.NotStarted || !j.NotTested || !strings.Contains(j.Reason, "docker could not start the container (exit 125)") ||
				!strings.Contains(j.Reason, "value is too precise") {
				t.Errorf("boot = %+v", j)
			}
		case "step":
			if j.NotTested || j.Reason != "exit code 127" {
				t.Errorf("step = %+v", j)
			}
		}
	}
	if nt := res.Untested(order); nt != nil {
		t.Errorf("a run with a real failure is not tested: %v", nt)
	}

	o2, out2 := setup(t, "  boot: {steps: [{run: 'true'}]}\n")
	injectingDocker(t, o2.Docker)
	res, err = Run(context.Background(), o2)
	if err != nil || res.OK || len(res.Failed([]string{"boot"})) != 0 {
		t.Fatalf("%v %+v\n%s", err, res, out2)
	}
	if nt := res.Untested([]string{"boot"}); !IsNotTested(nt) {
		t.Errorf("Untested = %v, want not tested", nt)
	}
}

// unreachableDocker is the real docker, except that for job "boot"'s containers (`run` and `inspect` alike) the
// daemon cannot be reached, as when it stops mid-run.
func unreachableDocker(t *testing.T, d *docker.CLI) {
	t.Helper()
	real, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker not available")
	}
	bin := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\ncase \"$*\" in\n  *\"idem-\"*\"-boot-\"[0-9]*) DOCKER_HOST=unix:///nonexistent.sock exec '" + real + "' \"$@\" ;;\nesac\nexec '" +
		real + "' \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d.Bin = bin
}

// Real Docker: a job whose daemon cannot be reached when its container should start is not tested, not failed:
// idem cannot claim its code failed.
func TestUnreachableDaemonIsNotTested(t *testing.T) {
	o, out := setup(t, "  boot: {steps: [{run: 'true'}]}\n")
	unreachableDocker(t, o.Docker)
	res, err := Run(context.Background(), o)
	if err != nil || res.OK || len(res.Failed([]string{"boot"})) != 0 {
		t.Fatalf("%v %+v\n%s", err, res, out)
	}
	if j := res.Jobs[0]; !j.StartFailed || !strings.Contains(j.Reason, "docker could not start the container") {
		t.Errorf("boot = %+v", j)
	}
	if !IsNotTested(res.Untested([]string{"boot"})) {
		t.Errorf("run not tested: %v", res.Untested([]string{"boot"}))
	}
}
