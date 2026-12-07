//go:build docker

package app

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

// Real binary, real Docker, one shared state directory: the heavy lane across runs (design §4.8.3, §4.8.4).

// laneCPUs skips the test on a Docker VM with fewer than four CPUs.
func laneCPUs(t *testing.T) {
	t.Helper()
	b, err := exec.Command("docker", "info", "-f", "{{.NCPU}}").Output()
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err != nil || n < 4 {
		t.Skipf("the Docker VM has %q CPUs; need at least 4", strings.TrimSpace(string(b)))
	}
}

// laneEnv is a repo whose commit holds jobs, sharing the scheduler's state with every env made with the same state.
func laneEnv(t *testing.T, state, jobs string) *env {
	t.Helper()
	e := setupEnv(t, newFakeGitHub(t), true)
	for i, v := range e.vars {
		if strings.HasPrefix(v, "XDG_STATE_HOME=") {
			e.vars[i] = "XDG_STATE_HOME=" + state
		}
	}
	if err := os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(busyboxConfig(dockerPlatform(t), jobs)), 0o644); err != nil {
		t.Fatal(err)
	}
	e.mustGit("commit", "-q", "-am", "jobs")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	return e
}

const laneUserConfig = "scheduler: enforce\nqueue: 90s\n"

// start runs `idem run` in e without waiting. The output is read once the process has ended.
func (e *env) start(userConfig string, args ...string) (*exec.Cmd, *bytes.Buffer) {
	e.t.Helper()
	cfgDir := filepath.Join(filepath.Dir(e.work), "config")
	_ = os.MkdirAll(filepath.Join(cfgDir, "idem"), 0o755)
	if err := os.WriteFile(filepath.Join(cfgDir, "idem", "config.yml"), []byte(userConfig), 0o644); err != nil {
		e.t.Fatal(err)
	}
	cmd := exec.Command(idemBin, append([]string{"run"}, args...)...)
	out := &bytes.Buffer{}
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = e.work, append(os.Environ(), append(e.vars, "XDG_CONFIG_HOME="+cfgDir)...), out, out
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	return cmd, out
}

// removeNamed removes the containers whose name contains name and everything labeled with their runs.
func removeNamed(name string) {
	ids, _ := exec.Command("docker", "ps", "-a", "-q", "--filter", "name="+name).Output()
	for _, id := range strings.Fields(string(ids)) {
		run, _ := exec.Command("docker", "inspect", "-f", `{{index .Config.Labels "`+docker.LabelRun+`"}}`, id).Output()
		if r := strings.TrimSpace(string(run)); r != "" {
			removeRunLabeled(r)
		}
		_ = exec.Command("docker", "rm", "-f", "-v", id).Run()
	}
}

func removeRunLabeled(run string) {
	if ids, _ := exec.Command("docker", "ps", "-a", "-q", "--filter", "label="+docker.LabelRun+"="+run).Output(); len(strings.Fields(string(ids))) > 0 {
		_ = exec.Command("docker", append([]string{"rm", "-f", "-v"}, strings.Fields(string(ids))...)...).Run()
	}
	if vols, _ := exec.Command("docker", "volume", "ls", "-q", "--filter", "label="+docker.LabelRun+"="+run).Output(); len(strings.Fields(string(vols))) > 0 {
		_ = exec.Command("docker", append([]string{"volume", "rm", "-f"}, strings.Fields(string(vols))...)...).Run()
	}
}

func laneMetrics(t *testing.T, e *env, job string) metrics.Line {
	t.Helper()
	ls, _ := metrics.Read(filepath.Join(e.stateDir(), "metrics"), time.Now().Add(-time.Hour))
	for _, l := range ls {
		if l.Kind == metrics.KindJob && l.Job == job {
			return l
		}
	}
	t.Fatalf("no metrics line for job %s: %+v", job, ls)
	return metrics.Line{}
}

// Two runs that each declare a heavy job queue for the one heavy slot, so their heavy windows do not overlap, and a
// third run's light job starts at once beside them (design §4.8.3, §4.8.4).
func TestTwoHeavyRunsQueueAndALightJobStartsAtOnce(t *testing.T) {
	laneCPUs(t)
	state := t.TempDir()
	const loop = "i=0; while [ $i -lt 8 ]; do echo tick $i; sleep 1; i=$((i+1)); done"
	alpha := laneEnv(t, state, "  alphajob: {heavy: true, steps: [{run: '"+loop+"'}]}\n")
	beta := laneEnv(t, state, "  betajob: {heavy: true, steps: [{run: '"+loop+"'}]}\n")
	gamma := laneEnv(t, state, "  gammajob: {steps: [{run: 'sleep 2; echo light'}]}\n")
	t.Cleanup(func() { removeNamed("-alphajob-"); removeNamed("-betajob-"); removeNamed("-gammajob-") })

	type started struct {
		cmd *exec.Cmd
		out *bytes.Buffer
	}
	var runs []started
	first := time.Now()
	for _, e := range []*env{alpha, beta, gamma} {
		c, o := e.start(laneUserConfig)
		runs = append(runs, started{c, o})
	}
	if d := time.Since(first); d > time.Second {
		t.Logf("the three runs started %s apart", d)
	}
	for i, r := range runs {
		if err := r.cmd.Wait(); err != nil {
			t.Fatalf("run %d: %v\n%s", i, err, r.out)
		}
	}
	a, b, g := laneMetrics(t, alpha, "alphajob"), laneMetrics(t, beta, "betajob"), laneMetrics(t, gamma, "gammajob")
	for _, l := range []metrics.Line{a, b} {
		if l.Lane != "heavy" || !l.LaneDeclared {
			t.Errorf("%s: lane %q declared %v, want a declared heavy job", l.Job, l.Lane, l.LaneDeclared)
		}
	}
	window := func(l metrics.Line) (time.Time, time.Time) {
		return l.At.Add(-time.Duration(l.DurMs) * time.Millisecond), l.At
	}
	as, ae := window(a)
	bs, be := window(b)
	if as.Before(be) && bs.Before(ae) {
		t.Errorf("the heavy windows overlap: alpha %s to %s, beta %s to %s", as.Format("15:04:05.000"), ae.Format("15:04:05.000"), bs.Format("15:04:05.000"), be.Format("15:04:05.000"))
	}
	// Each lane spaces its own admissions, and a decision without a fresh reading takes a machine sample (design
	// §4.8.3). The bound is the loose one from when admissions were spaced machine-wide. It never waits for the heavy
	// lane.
	if g.WaitedFor == load.WaitedHeavy {
		t.Errorf("the light job waited for the heavy lane")
	}
	if turn := 3 * (sched.DefaultSpacing + 5*time.Second); time.Duration(g.QueueMs)*time.Millisecond >= turn {
		t.Errorf("the light job queued %d ms, want under %s", g.QueueMs, turn)
	}
	t.Logf("queueMs: alpha %d (%s), beta %d (%s), gamma %d (%s)", a.QueueMs, a.WaitedFor, b.QueueMs, b.WaitedFor, g.QueueMs, g.WaitedFor)
}

// Design §4.8.3, "A holder that is gone": an idem killed outright (SIGKILL: no cleanup) leaves its heavy container
// running and its lease behind. The next run's heavy waiter reaps the container, takes the slot, and its job starts.
func TestKilledHeavyHolderRunIsReapedByTheNextRun(t *testing.T) {
	laneCPUs(t)
	state := t.TempDir()
	alpha := laneEnv(t, state, "  alphajob: {heavy: true, steps: [{run: 'sleep 600'}]}\n")
	beta := laneEnv(t, state, "  betajob: {heavy: true, steps: [{run: 'echo started'}]}\n")
	t.Cleanup(func() { removeNamed("-alphajob-"); removeNamed("-betajob-") })

	running := func() bool {
		out, _ := exec.Command("docker", "ps", "-q", "--filter", "name=-alphajob-").Output()
		return strings.TrimSpace(string(out)) != ""
	}
	cmd, out := alpha.start(laneUserConfig)
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	for deadline := time.Now().Add(40 * time.Second); !running(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("alpha's container never started:\n%s", out)
		}
	}
	_ = cmd.Process.Kill()
	<-exited
	if !running() {
		t.Fatal("fixture: alpha's container died with idem")
	}

	start := time.Now()
	bcmd, bout := beta.start(laneUserConfig)
	bexited := make(chan error, 1)
	go func() { bexited <- bcmd.Wait() }()
	t.Cleanup(func() { _ = bcmd.Process.Kill() })
	var reapedAt time.Duration
	for deadline := time.Now().Add(15 * time.Second); reapedAt == 0; time.Sleep(200 * time.Millisecond) {
		if !running() {
			reapedAt = time.Since(start)
		} else if time.Now().After(deadline) {
			t.Fatalf("alpha's container still runs 15 s after beta started:\n%s", bout)
		}
	}
	select {
	case err := <-bexited:
		if err != nil {
			t.Fatalf("beta's run: %v\n%s", err, bout)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("beta's heavy job did not finish within 30 s of its start:\n%s", bout)
	}
	b := laneMetrics(t, beta, "betajob")
	t.Logf("alpha's container gone %s after beta started; beta queued %d ms", reapedAt.Round(time.Millisecond), b.QueueMs)
	if b.QueueMs > 30000 {
		t.Errorf("beta's heavy job queued %d ms", b.QueueMs)
	}
}

// Two jobs of one run share a cache volume: a holds a flock on it while it works with no output, b waits for it. b's
// container is blocked on a's work, not hung, so the hang rule lets it wait (design §4.8.6, the run-wide rule).
func TestJobWaitingOnAnotherJobsFlockIsNotHung(t *testing.T) {
	laneCPUs(t)
	state := t.TempDir()
	e := laneEnv(t, state, `  flocka:
    hang: 10s
    steps:
      - run: |
          flock /work/l sh -c 'end=$(( $(date +%s) + 25 )); while [ $(date +%s) -lt $end ]; do :; done'
  flockb:
    hang: 10s
    steps:
      - run: |
          sleep 2
          echo wait
          flock /work/l true
`)
	t.Cleanup(func() {
		removeNamed("-flocka-")
		removeNamed("-flockb-")
	})
	cmd, out := e.start("scheduler: observe\n", "--parallel", "2")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("idem run: %v\n%s", err, out)
	}
	s := out.String()
	if !strings.Contains(s, "✓ flocka") || !strings.Contains(s, "✓ flockb") || strings.Contains(s, "hung") {
		t.Errorf("want both jobs passed and none hung:\n%s", s)
	}
	if l := laneMetrics(t, e, "flockb"); l.Hung || l.Outcome != "pass" {
		t.Errorf("flockb: hung %v outcome %q", l.Hung, l.Outcome)
	}
}
