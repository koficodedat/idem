//go:build soak

package app

// Soak test: a synthetic heavy job under real host load (design §10). Run it by hand before each scheduler release:
//
//	make soak
//
// It spins the host's CPUs with `yes` for up to about 90 minutes, so the owner must approve each run. It is not part
// of `go test ./...`, `make test` or `make test-docker`.
//
// Safety rules (the test enforces the first four before any case starts):
//   - It stops at once (a failure, not a skip) when `idem load` against the REAL state directory shows a lease or a
//     waiter, when the host has fewer than 4 CPUs, when a `yes` process or a container labeled idem.run already
//     exists, or when Docker does not answer. Running `idem load` on the real state is the only thing it does there;
//     like any `idem load`, that removes the lease files of holders that are gone, as the next real run would. It
//     runs it again before each case and stops if a real run started meanwhile.
//   - It removes only the containers and volumes whose idem.pid label names an idem it started, never a real run's.
//   - Everything it runs uses an isolated HOME, XDG_STATE_HOME, XDG_CONFIG_HOME and XDG_CACHE_HOME under a temp
//     directory, so it never reads or writes the owner's idem state, config, records or metrics. (Docker's own config
//     directory is passed through so the CLI finds its socket.)
//   - Every `yes` is started under a watchdog that ends it when the test process is gone, and is killed in t.Cleanup
//     and on SIGINT or SIGTERM of the test.
//   - After every case: no container or volume of its own idem runs, no lease file, no `yes` left.
//
// Calibration: the first case that runs measures the job's time on a quiet machine. The load cases give the job a
// timeout of 1.2 times that time, so a loaded machine reaches it. If the job is too short or too long for that to
// mean anything, the test stops and says so: set IDEM_SOAK_UNITS (units of work per thread, default 100).
//
// Cases (every `idem run` must also return within its limits.run plus 30 s, design §4.8.5, property P5):
//
//	quiet                  work, quiet machine                          exit 0, pass; sets the calibration
//	6 yes                  work, 6 host `yes`                           exit 0 or 3 (stop timeout), never 1
//	12 yes                 work, 12 host `yes`, 1.2x timeout            exit 3 (stop timeout) or 0, never 1
//	hung                   sleep, network off, hang 30s                 exit 1, hung, stopped within 60 s
//	silent spin            spin, no output, hang 30s, timeout 50s       exit 3, stop timeout, not hung
//	fail                   fail (exit 1), quiet and with 12 `yes`       exit 1 both times, outcome gate
//	three repos            three heavy jobs and a light job each        heavy windows never overlap; light jobs never
//	                                                                    wait for the heavy lane; each starts within its
//	                                                                    admission turn; heavy runs pass or are out of
//	                                                                    push time
//	SIGTERM                SIGTERM to idem mid-run                      exit 2, no records, containers gone in 30 s
//	slow second step       a 20 s first step, then a silent step, 30s   not hung while step 1 runs; hung after step 2
//	killed heavy lock      `idem lock --heavy` killed with SIGKILL      the next heavy run starts within 30 s and the
//	                       then a heavy run from another repo           orphaned process group is stopped
//	Docker refuses         weight: {mem: 1k} (Docker's minimum is 6m)   exit 2, nothing recorded
//
// Cases that cannot be automated, to run by hand on the owner's Mac with no other idem run active:
//
//  1. Quit Docker Desktop in the middle of a `work` run. Expect: not tested (exit 2 for a start failure, never a
//     failure of the job), nothing recorded or posted, and no lease file under `$XDG_STATE_HOME/idem/sched/leases`
//     30 seconds later. Start Docker Desktop again afterwards.
//  2. Start a `work` job that prints a line every 30 s (UNITS and LOOP sized for that) with `hang: 1m`, and run
//     `pmset sleepnow` for 2 minutes in the middle of it. Expect: no hang is reported on wake-up, and the job's own
//     `timeout` did not count the time asleep (it is measured on the clock that stops while the machine sleeps).
//
// A job that a clock stops (silent spin, 12 yes) is not tested: exit 3 and a metrics line with stop "timeout",
// never a failure.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/load"
	idemlock "github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
)

// soakImage is the tiny public image the docker tests use, by digest.
const soakImage = "sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

// soakP5 is the margin P5 allows past limits.run.
const soakP5 = 30 * time.Second

// ---- processes the test starts ----

// soakProcs holds the process groups the test started: groups while their leader has not been waited for (they may
// be killed), and started for good (an idem pid in a container label is the test's own only when it is there).
var soakProcs struct {
	mu      sync.Mutex
	groups  map[int]bool
	started map[int]bool
}

func soakTrack(pgid int) {
	soakProcs.mu.Lock()
	defer soakProcs.mu.Unlock()
	if soakProcs.groups == nil {
		soakProcs.groups, soakProcs.started = map[int]bool{}, map[int]bool{}
	}
	soakProcs.groups[pgid], soakProcs.started[pgid] = true, true
}

// soakUntrack forgets a group whose leader has been waited for: its number may be reused, so it is never killed.
func soakUntrack(pgid int) {
	soakProcs.mu.Lock()
	defer soakProcs.mu.Unlock()
	delete(soakProcs.groups, pgid)
}

// soakMine says whether an idem.pid label names an idem the test started: one it still tracks, or one that has
// exited (a live process with that pid after the test's ended is someone else's).
func soakMine(pid string) bool {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 {
		return false
	}
	soakProcs.mu.Lock()
	defer soakProcs.mu.Unlock()
	if !soakProcs.started[n] {
		return false
	}
	return soakProcs.groups[n] || syscall.Kill(n, 0) != nil
}

// soakKillAll kills every process group the test started that is still tracked.
func soakKillAll() {
	soakProcs.mu.Lock()
	defer soakProcs.mu.Unlock()
	for g := range soakProcs.groups {
		_ = syscall.Kill(-g, syscall.SIGKILL)
	}
}

// soakBuf is an output buffer that can be read while a process still writes to it.
type soakBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *soakBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *soakBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// soakYes starts n `yes` processes, each under a watchdog that ends it within 2 s of the test process ending, and
// returns the function that stops them (it can be called more than once).
func soakYes(t *testing.T, n int) func() {
	t.Helper()
	const watchdog = `yes >/dev/null & y=$!; while kill -0 "$PPID" 2>/dev/null; do sleep 2; done; kill "$y"`
	var cmds []*exec.Cmd
	for i := 0; i < n; i++ {
		c := exec.Command("sh", "-c", watchdog)
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := c.Start(); err != nil {
			t.Fatalf("starting yes: %v", err)
		}
		soakTrack(c.Process.Pid)
		cmds = append(cmds, c)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			for _, c := range cmds {
				_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
			}
			for _, c := range cmds {
				_ = c.Wait()
				soakUntrack(c.Process.Pid)
			}
		})
	}
	t.Cleanup(stop)
	time.Sleep(3 * time.Second) // let the load build before the run starts
	return stop
}

func soakYesLeft() []string {
	out, _ := exec.Command("pgrep", "-x", "yes").Output()
	return strings.Fields(string(out))
}

// ---- Docker and the real machine ----

func soakDockerOut(args ...string) (string, error) {
	out, err := exec.Command("docker", args...).Output()
	return strings.TrimSpace(string(out)), err
}

// soakItem is a container or volume labeled idem.run, and the pid of the idem that made it.
type soakItem struct {
	volume  bool
	id, pid string
}

func (i soakItem) String() string {
	if i.volume {
		return "volume " + i.id + " (idem pid " + i.pid + ")"
	}
	return "container " + i.id + " (idem pid " + i.pid + ")"
}

// soakLabeled lists the containers and volumes labeled idem.run, whichever run made them.
func soakLabeled() []soakItem {
	var all []soakItem
	for _, args := range [][]string{
		{"ps", "-a", "--filter", "label=idem.run", "--format", `{{.ID}} {{.Label "idem.pid"}}`},
		{"volume", "ls", "--filter", "label=idem.run", "--format", `{{.Name}} {{.Label "idem.pid"}}`},
	} {
		out, _ := exec.Command("docker", args...).Output()
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if f := strings.Fields(line); len(f) > 0 {
				it := soakItem{volume: args[0] == "volume", id: f[0]}
				if len(f) > 1 {
					it.pid = f[1]
				}
				all = append(all, it)
			}
		}
	}
	return all
}

// soakMineLabeled is soakLabeled cut to what an idem the test started made. A real run's containers are never
// touched.
func soakMineLabeled() []soakItem {
	var mine []soakItem
	for _, it := range soakLabeled() {
		if soakMine(it.pid) {
			mine = append(mine, it)
		}
	}
	return mine
}

// soakRemoveLabeled removes the containers, then the volumes, that an idem the test started left.
func soakRemoveLabeled() {
	var ids, vols []string
	for _, it := range soakMineLabeled() {
		if it.volume {
			vols = append(vols, it.id)
		} else {
			ids = append(ids, it.id)
		}
	}
	if len(ids) > 0 {
		_ = exec.Command("docker", append([]string{"rm", "-f", "-v"}, ids...)...).Run()
	}
	if len(vols) > 0 {
		_ = exec.Command("docker", append([]string{"volume", "rm", "-f"}, vols...)...).Run()
	}
}

// soakRealIdle stops the soak when `idem load` against the REAL state directory shows a lease or a waiter. That
// `idem load` changes nothing but the lease files of holders that are gone, which it removes as any run would.
func soakRealIdle(t *testing.T, why string) {
	t.Helper()
	out, err := exec.Command(idemBin, "load", "--json").Output()
	if err != nil {
		t.Fatalf("idem load (real state) failed, so no active run can be ruled out: %v", err)
	}
	var snap load.Snapshot
	if err := json.Unmarshal(bytes.TrimSpace(out), &snap); err != nil {
		t.Fatalf("idem load --json: %v\n%s", err, out)
	}
	if len(snap.Leases) > 0 || len(snap.Queue) > 0 {
		t.Fatalf("%s (%d leases, %d waiting): wait until `idem load` shows none", why, len(snap.Leases), len(snap.Queue))
	}
}

// soakSuite is what the cases share: the machine's facts and the calibration.
type soakSuite struct {
	platform  string
	vmCPUs    int
	units     int
	dockerCfg string
	quiet     time.Duration // the job's time on a quiet machine; 0 until measured
}

// soakPreflight stops the test unless it is safe to load this machine.
func soakPreflight(t *testing.T) *soakSuite {
	t.Helper()
	if n := runtime.NumCPU(); n < 4 {
		t.Fatalf("this host has %d CPUs; the soak needs at least 4", n)
	}
	s := &soakSuite{units: 100}
	if v := os.Getenv("IDEM_SOAK_UNITS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			t.Fatalf("IDEM_SOAK_UNITS=%q is not a positive number", v)
		}
		s.units = n
	}
	ncpu, err := soakDockerOut("info", "-f", "{{.NCPU}}")
	if err != nil {
		t.Fatalf("Docker does not answer: %v", err)
	}
	if s.vmCPUs, err = strconv.Atoi(ncpu); err != nil || s.vmCPUs < 1 {
		t.Fatalf("docker info reports %q CPUs", ncpu)
	}
	if s.platform, err = soakDockerOut("version", "--format", "{{.Server.Os}}/{{.Server.Arch}}"); err != nil {
		t.Fatalf("docker version: %v", err)
	}
	s.dockerCfg = os.Getenv("DOCKER_CONFIG")
	if s.dockerCfg == "" {
		home, _ := os.UserHomeDir()
		s.dockerCfg = filepath.Join(home, ".docker")
	}
	// A real idem run on this machine would be disturbed by the load, and would disturb the measurements.
	soakRealIdle(t, "a real idem run is active")
	if left := soakYesLeft(); len(left) > 0 {
		t.Fatalf("a yes process already runs (pids %v): stop it first", left)
	}
	if left := soakLabeled(); len(left) > 0 {
		t.Fatalf("containers or volumes labeled idem.run exist (%v): a run is active or left them", left)
	}
	return s
}

// ---- one case: an isolated state, config and home, and the repos that share them ----

type soakCase struct {
	t     *testing.T
	s     *soakSuite
	root  string
	state string // XDG_STATE_HOME
}

func (s *soakSuite) newCase(t *testing.T, userConfig string) *soakCase {
	t.Helper()
	// A real push may start while the soak runs: the soak stops, and touches nothing that is not its own.
	soakRealIdle(t, "a real idem run started during the soak")
	root := t.TempDir()
	c := &soakCase{t: t, s: s, root: root, state: filepath.Join(root, "state")}
	cfg := filepath.Join(root, "config")
	if err := os.MkdirAll(filepath.Join(cfg, "idem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "idem", "config.yml"), []byte(userConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	// What a failed case leaves must not reach the next one.
	t.Cleanup(soakRemoveLabeled)
	return c
}

func (c *soakCase) stateDir() string { return filepath.Join(c.state, "idem") }

func (c *soakCase) leases() []string {
	es, _ := os.ReadDir(filepath.Join(c.stateDir(), "sched", "leases"))
	var out []string
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	return out
}

// clean fails the case when it left a container, a volume, a lease or a `yes` behind. Things may take a moment to go.
func (c *soakCase) clean(t *testing.T) {
	t.Helper()
	var left []string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		left = left[:0]
		for _, l := range soakMineLabeled() {
			left = append(left, "docker:"+l.String())
		}
		for _, l := range c.leases() {
			left = append(left, "lease:"+l)
		}
		for _, y := range soakYesLeft() {
			left = append(left, "yes:"+y)
		}
		if len(left) == 0 || time.Now().After(deadline) {
			break
		}
	}
	if len(left) > 0 {
		t.Errorf("left behind after the case: %v", left)
	}
}

// soakRepo is a repo whose commit holds work.sh and a .idem.yml, sharing the case's state.
type soakRepo struct {
	*env
	c     *soakCase
	limit time.Duration // limits.run
}

func soakSecs(d time.Duration) string { return fmt.Sprintf("%ds", int(d.Round(time.Second).Seconds())) }

// repo makes a repo with the jobs (YAML under `jobs:`, two-space indented) and limits.run = run.
func (c *soakCase) repo(run time.Duration, jobs string) *soakRepo {
	t := c.t
	t.Helper()
	e := setupEnv(t, newFakeGitHub(t), true)
	for i, v := range e.vars {
		if strings.HasPrefix(v, "XDG_STATE_HOME=") {
			e.vars[i] = "XDG_STATE_HOME=" + c.state
		}
	}
	e.vars = append(e.vars, "HOME="+filepath.Join(c.root, "home"), "XDG_CONFIG_HOME="+filepath.Join(c.root, "config"),
		"XDG_CACHE_HOME="+filepath.Join(c.root, "cache"), "DOCKER_CONFIG="+c.s.dockerCfg)
	conf := "version: 1\nimage:\n  ref: busybox\n  index: " + soakImage + "\n  platforms:\n    " + c.s.platform + ": " + soakImage +
		"\nlimits: {run: " + soakSecs(run) + ", job: " + soakSecs(run) + "}\njobs:\n" + jobs
	if err := os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join("testdata", "soak", "work.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.work, "work.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	e.mustGit("add", ".idem.yml", "work.sh")
	e.mustGit("commit", "-q", "-m", "soak jobs")
	e.mustGit("push", "-q", "--no-verify", "origin", "main")
	return &soakRepo{env: e, c: c, limit: run}
}

// soakRun is an `idem run` in progress.
type soakRun struct {
	t     *testing.T
	r     *soakRepo
	cmd   *exec.Cmd
	out   *soakBuf
	began time.Time
	ended time.Time
	err   error
	done  chan struct{}
}

func (r *soakRepo) start(args ...string) *soakRun {
	t := r.c.t
	t.Helper()
	cmd := exec.Command(idemBin, append([]string{"run"}, args...)...)
	run := &soakRun{t: t, r: r, cmd: cmd, out: &soakBuf{}, done: make(chan struct{})}
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = r.work, append(os.Environ(), r.vars...), run.out, run.out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	run.began = time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	soakTrack(cmd.Process.Pid)
	go func() {
		run.err = cmd.Wait()
		run.ended = time.Now()
		soakUntrack(cmd.Process.Pid)
		close(run.done)
	}()
	t.Cleanup(func() {
		select {
		case <-run.done: // waited for: the group number may be reused
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	return run
}

// wait returns the exit code, the output and the time the run took. It fails the case when the run did not return
// within limits.run + 30 s (P5): past that the run is killed, so a stuck idem cannot hold the soak for good.
func (r *soakRun) wait() (int, string, time.Duration) {
	t := r.t
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(r.r.limit + soakP5 + 2*time.Minute):
		_ = syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL)
		<-r.done
		t.Fatalf("idem run still ran %s past limits.run %s; killed it:\n%s", soakP5+2*time.Minute, r.r.limit, r.out)
	}
	code := 0
	var ee *exec.ExitError
	if errors.As(r.err, &ee) {
		code = ee.ExitCode()
	} else if r.err != nil {
		t.Fatalf("idem run: %v", r.err)
	}
	took := r.ended.Sub(r.began)
	if took > r.r.limit+soakP5 {
		t.Errorf("idem run took %s, past limits.run %s + 30 s (P5):\n%s", took.Round(time.Second), r.r.limit, r.out)
	}
	return code, r.out.String(), took
}

// job returns the newest metrics line of the job written since the time.
func (r *soakRepo) job(name string, since time.Time) metrics.Line {
	t := r.c.t
	t.Helper()
	ls, _ := metrics.Read(filepath.Join(r.stateDir(), "metrics"), since)
	var got *metrics.Line
	for i := range ls {
		if ls[i].Kind == metrics.KindJob && ls[i].Job == name && (got == nil || ls[i].At.After(got.At)) {
			got = &ls[i]
		}
	}
	if got == nil {
		t.Fatalf("no metrics line for job %s since %s: %+v", name, since.Format(time.TimeOnly), ls)
	}
	return *got
}

// ---- the jobs ----

// work is a heavy job running work.sh in the given mode on as many threads as the Docker VM has CPUs.
func (s *soakSuite) work(name, mode string, timeout time.Duration, extra string) string {
	return fmt.Sprintf("  %s:\n    heavy: true\n    timeout: %s\n%s    steps:\n      - run: 'MODE=%s THREADS=%d UNITS=%d sh work.sh'\n",
		name, soakSecs(timeout), extra, mode, s.vmCPUs, s.units)
}

const soakLight = "  %s:\n    heavy: false\n    steps:\n      - run: 'sleep 2; echo light'\n"

// soakLightQueue is the longest a light job may queue in the three-repo burst: the release's light-queue target.
const soakLightQueue = 10 * time.Second

func soakUser(queue time.Duration) string {
	return "scheduler: enforce\nqueue: " + soakSecs(queue) + "\n"
}

// measure runs the work job on a quiet machine once and keeps its time as the calibration.
func (s *soakSuite) measure(t *testing.T) time.Duration {
	t.Helper()
	if s.quiet > 0 {
		return s.quiet
	}
	c := s.newCase(t, soakUser(5*time.Minute))
	r := c.repo(10*time.Minute, s.work("work", "work", 9*time.Minute, ""))
	since := time.Now().Add(-time.Second)
	code, out, took := r.start().wait()
	if code != 0 {
		t.Fatalf("the quiet run did not pass (exit %d):\n%s", code, out)
	}
	l := r.job("work", since)
	if l.Outcome != "pass" {
		t.Errorf("quiet run: outcome %q, want pass", l.Outcome)
	}
	d := time.Duration(l.DurMs) * time.Millisecond
	t.Logf("quiet machine: the job took %s (the run %s); %d threads x %d units", d.Round(100*time.Millisecond), took.Round(100*time.Millisecond), s.vmCPUs, s.units)
	if d < 10*time.Second || d > 150*time.Second {
		t.Fatalf("the job took %s on a quiet machine; the soak needs 10 s to 150 s. Set IDEM_SOAK_UNITS (now %d) to about %d",
			d, s.units, int(float64(s.units)*40/d.Seconds())+1)
	}
	c.clean(t)
	s.quiet = d
	return d
}

// timeout is 1.2 times the quiet time, rounded up to whole seconds.
func (s *soakSuite) timeout(t *testing.T) time.Duration {
	q := s.measure(t)
	return time.Duration((q.Seconds()*1.2)+1) * time.Second
}

// ---- the cases ----

func TestSoak(t *testing.T) {
	s := soakPreflight(t)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		if _, ok := <-sig; ok {
			soakKillAll()
			soakRemoveLabeled()
			os.Exit(130)
		}
	}()
	t.Cleanup(func() { signal.Stop(sig); close(sig) })
	t.Cleanup(soakKillAll)

	t.Run("quiet machine", func(t *testing.T) { s.measure(t) })

	// Under host load the job passes, or a clock stops it and it is not tested: never a failure (design §4.8.5).
	loaded := func(t *testing.T, yes int, wantStopped bool) {
		to := s.timeout(t)
		c := s.newCase(t, soakUser(5*time.Minute))
		r := c.repo(3*to+60*time.Second, s.work("work", "work", to, ""))
		stop := soakYes(t, yes)
		since := time.Now().Add(-time.Second)
		code, out, took := r.start().wait()
		stop()
		l := r.job("work", since)
		t.Logf("%d yes: exit %d after %s; job %s, outcome %s, stop %q, timeout %s", yes, code, took.Round(time.Second),
			time.Duration(l.DurMs)*time.Millisecond, l.Outcome, l.Stop, to)
		switch code {
		case 0:
			if l.Outcome != "pass" {
				t.Errorf("exit 0 but outcome %q", l.Outcome)
			}
			if wantStopped {
				t.Logf("the job passed under %d yes: the load did not slow it past 1.2x its quiet time", yes)
			}
		case 3:
			if l.Stop != "timeout" || l.Hung {
				t.Errorf("exit 3, want stop timeout and not hung: stop %q hung %v\n%s", l.Stop, l.Hung, out)
			}
		default:
			t.Errorf("exit %d under load, want 0 or 3 (never a failure):\n%s", code, out)
		}
		c.clean(t)
	}
	t.Run("6 host yes", func(t *testing.T) { loaded(t, 6, false) })
	t.Run("12 host yes", func(t *testing.T) { loaded(t, 12, true) })

	t.Run("sleeping job, network off, hang 30s", func(t *testing.T) {
		c := s.newCase(t, soakUser(5*time.Minute))
		r := c.repo(4*time.Minute, s.work("sleepy", "sleep", 3*time.Minute, "    hang: 30s\n"))
		since := time.Now().Add(-time.Second)
		code, out, _ := r.start().wait()
		l := r.job("sleepy", since)
		if code != 1 || !l.Hung || !strings.Contains(out, "hung") {
			t.Errorf("want a failure (exit 1) and hung: exit %d, hung %v:\n%s", code, l.Hung, out)
		}
		if l.DurMs > 60000 {
			t.Errorf("the hung job ran %d ms; it should stop within 60 s", l.DurMs)
		}
		c.clean(t)
	})

	t.Run("silent spin is not hung", func(t *testing.T) {
		c := s.newCase(t, soakUser(5*time.Minute))
		// The window is 30 s and the job's timeout 50 s: a hang would fire near 35 s, so reaching 50 s shows none did.
		r := c.repo(4*time.Minute, strings.Replace(s.work("spinner", "spin", 50*time.Second, "    hang: 30s\n"), fmt.Sprintf("THREADS=%d", s.vmCPUs), "THREADS=1", 1))
		since := time.Now().Add(-time.Second)
		code, out, _ := r.start().wait()
		l := r.job("spinner", since)
		if code != 3 || l.Hung || l.Stop != "timeout" || strings.Contains(out, "hung: no output") {
			t.Errorf("want not tested at the timeout (exit 3, stop timeout, not hung): exit %d, stop %q, hung %v:\n%s", code, l.Stop, l.Hung, out)
		}
		c.clean(t)
	})

	t.Run("failing job fails, quiet and loaded", func(t *testing.T) {
		c := s.newCase(t, soakUser(5*time.Minute))
		r := c.repo(5*time.Minute, s.work("failing", "fail", 3*time.Minute, ""))
		check := func(label string) {
			since := time.Now().Add(-time.Second)
			code, out, _ := r.start().wait()
			l := r.job("failing", since)
			// The label is `gate`, or `load-affected` when the host was over its ceiling as the job failed (an
			// informational label: the verdict is the same failure either way, design §4.8.9).
			if code != 1 || (l.Outcome != "gate" && l.Outcome != "load-affected") || l.Hung || l.Stop != "" {
				t.Errorf("%s: want a failure (exit 1, outcome gate or load-affected): exit %d, outcome %q, stop %q, hung %v:\n%s", label, code, l.Outcome, l.Stop, l.Hung, out)
			}
		}
		check("quiet")
		stop := soakYes(t, 12)
		check("12 yes")
		stop()
		c.clean(t)
	})

	t.Run("three repos, three heavy jobs and a light job each", func(t *testing.T) {
		q := s.measure(t)
		limit := 2*q + 40*time.Second
		c := s.newCase(t, soakUser(4*q+2*time.Minute))
		names := []string{"alpha", "beta", "gamma"}
		var repos []*soakRepo
		for _, n := range names {
			repos = append(repos, c.repo(limit, s.work("heavy"+n, "work", 3*q+time.Minute, "")+fmt.Sprintf(soakLight, "light"+n)))
		}
		since := time.Now().Add(-time.Second)
		var runs []*soakRun
		for _, r := range repos {
			runs = append(runs, r.start())
		}
		type win struct {
			name       string
			start, end time.Time
		}
		var wins []win
		for i, run := range runs {
			code, out, _ := run.wait()
			n := names[i]
			switch code {
			case 0:
			case 3:
				if !strings.Contains(out, "out of push time") {
					t.Errorf("%s: exit 3 but not for the run's time:\n%s", n, out)
				}
			default:
				t.Errorf("%s: exit %d, want 0 or 3 (a heavy run waiting its turn is never a failure):\n%s", n, code, out)
			}
			h := repos[i].job("heavy"+n, since)
			if !h.NotStarted && !h.Cancelled && h.Stop == "" {
				wins = append(wins, win{n, h.At.Add(-time.Duration(h.DurMs) * time.Millisecond), h.At})
			}
			// Each lane spaces its own admissions (design §4.8.3): the three light jobs come a light spacing apart,
			// after one machine sample for the first decision. The bound is the release's light-queue target, 10 s
			// (measured: 4.1, 5.1 and 6.2 s on a 12-CPU Mac); the machine-wide 3 s spacing this replaced queued the
			// last light job 14.7 s, which it must catch.
			l := repos[i].job("light"+n, since)
			if l.WaitedFor == load.WaitedHeavy {
				t.Errorf("light job of %s waited for the heavy lane", n)
			}
			if time.Duration(l.QueueMs)*time.Millisecond >= soakLightQueue {
				t.Errorf("light job of %s queued %d ms, want under %s", n, l.QueueMs, soakLightQueue)
			}
			t.Logf("%s: exit %d; heavy outcome %s queued %d ms (waited for %q); light queued %d ms", n, code, h.Outcome, h.QueueMs, h.WaitedFor, l.QueueMs)
		}
		sort.Slice(wins, func(i, j int) bool { return wins[i].start.Before(wins[j].start) })
		for i := 1; i < len(wins); i++ {
			if wins[i].start.Before(wins[i-1].end) {
				t.Errorf("heavy windows overlap: %s ends %s, %s starts %s", wins[i-1].name, wins[i-1].end.Format("15:04:05.000"), wins[i].name, wins[i].start.Format("15:04:05.000"))
			}
		}
		c.clean(t)
	})

	t.Run("SIGTERM mid-run", func(t *testing.T) {
		c := s.newCase(t, soakUser(5*time.Minute))
		r := c.repo(5*time.Minute, strings.Replace(s.work("termed", "work", 4*time.Minute, ""), fmt.Sprintf("UNITS=%d", s.units), "UNITS=100000", 1))
		run := r.start()
		for deadline := time.Now().Add(90 * time.Second); len(soakMineLabeled()) == 0; time.Sleep(500 * time.Millisecond) {
			select {
			case <-run.done:
				t.Fatalf("idem ended before its container started:\n%s", run.out)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("no container started within 90 s:\n%s", run.out)
			}
		}
		time.Sleep(3 * time.Second)
		termAt := time.Now()
		_ = run.cmd.Process.Signal(syscall.SIGTERM)
		code, out, _ := run.wait()
		if code != 2 || !strings.Contains(out, "not tested") {
			t.Errorf("want not tested, exit 2: exit %d:\n%s", code, out)
		}
		sha := r.mustGit("rev-parse", "HEAD")
		if p := r.store().ReadPass(sha); p != nil {
			t.Errorf("a pass record exists for the interrupted run: %+v", p)
		}
		if runs, _ := r.store().Runs(sha); len(runs) > 0 {
			t.Errorf("a run record exists for the interrupted run: %d", len(runs))
		}
		for len(soakMineLabeled()) > 0 {
			if time.Since(termAt) > 30*time.Second {
				t.Errorf("containers still exist 30 s after SIGTERM: %v", soakMineLabeled())
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		c.clean(t)
	})

	t.Run("a slow first step, then a silent step", func(t *testing.T) {
		// idem starts every step with `--entrypoint sh`, so an image whose entrypoint is slow cannot exist. The first
		// step takes 20 s instead; the hang window (30 s) must start when the second step does, not at the job's start.
		c := s.newCase(t, soakUser(5*time.Minute))
		job := "  twostep:\n    heavy: true\n    timeout: 3m\n    hang: 30s\n    steps:\n      - run: 'sleep 20; echo first step done'\n      - run: 'MODE=sleep sh work.sh'\n"
		r := c.repo(5*time.Minute, job)
		since := time.Now().Add(-time.Second)
		code, out, _ := r.start().wait()
		l := r.job("twostep", since)
		if code != 1 || !l.Hung {
			t.Errorf("want a failure, hung: exit %d, hung %v:\n%s", code, l.Hung, out)
		}
		if l.DurMs < 20000+30000-1000 {
			t.Errorf("hung after %d ms: not 30 s after the second step began (about 20 s in)", l.DurMs)
		}
		if l.DurMs > 90000 {
			t.Errorf("hung after %d ms, want about 55 s", l.DurMs)
		}
		c.clean(t)
	})

	t.Run("killed heavy lock holder", func(t *testing.T) {
		c := s.newCase(t, soakUser(5*time.Minute))
		r := c.repo(4*time.Minute, fmt.Sprintf("  after:\n    heavy: true\n    timeout: 2m\n    steps:\n      - run: 'MODE=work THREADS=%d UNITS=3 sh work.sh'\n", s.vmCPUs))
		pidfile := filepath.Join(c.root, "lock.pid")
		script, _ := filepath.Abs(filepath.Join("testdata", "soak", "work.sh"))
		lock := exec.Command(idemBin, "lock", "soaklock", "--heavy", "--timeout", "10m", "--", "sh", script)
		lock.Dir = c.root
		lock.Env = append(append(os.Environ(), r.vars...), "MODE=sleep", "SLEEP=600", "PIDFILE="+pidfile)
		// The output goes to a file, not a pipe: the command's group outlives the killed idem and holds a pipe's write
		// end open, so Wait would block until that group ended (the first soak run waited 10 minutes here).
		lockOutFile, err := os.Create(filepath.Join(c.root, "lock.out"))
		if err != nil {
			t.Fatal(err)
		}
		defer lockOutFile.Close()
		lock.Stdout, lock.Stderr = lockOutFile, lockOutFile
		lock.WaitDelay = 2 * time.Second
		lock.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := lock.Start(); err != nil {
			t.Fatal(err)
		}
		soakTrack(lock.Process.Pid)
		lockDone := make(chan struct{})
		go func() { _ = lock.Wait(); soakUntrack(lock.Process.Pid); close(lockDone) }()
		pgid := 0
		var pgidAt time.Time // when the test first read the group from the pidfile
		pgidGone := false    // seen gone: its number may be reused, so it is never killed
		t.Cleanup(func() {
			select {
			case <-lockDone:
			default:
				_ = syscall.Kill(-lock.Process.Pid, syscall.SIGKILL)
			}
			// Only while it is still the group the test read: its leader started before then (as idem's own reap
			// checks), and it is not this process's or its parent's group.
			if pgid > 0 && !pgidGone && idemlock.OwnsGroup(pgid, pgidAt) {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		})
		for deadline := time.Now().Add(30 * time.Second); pgid == 0 || len(c.leases()) == 0; time.Sleep(200 * time.Millisecond) {
			if b, err := os.ReadFile(pidfile); err == nil && pgid == 0 {
				pgid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
				pgidAt = time.Now()
			}
			if time.Now().After(deadline) {
				out, _ := os.ReadFile(lockOutFile.Name())
				t.Fatalf("the heavy lock never held a lease (pgid %d, leases %v):\n%s", pgid, c.leases(), out)
			}
		}
		if err := lock.Process.Kill(); err != nil { // SIGKILL: no cleanup, the lease stays
			t.Fatal(err)
		}
		<-lockDone
		if syscall.Kill(-pgid, 0) != nil {
			t.Fatalf("fixture: the command's process group %d did not outlive idem", pgid)
		}
		since := time.Now().Add(-time.Second)
		code, out, took := r.start().wait()
		l := r.job("after", since)
		if code != 0 || l.QueueMs > 30000 {
			t.Errorf("the next heavy run: exit %d, queued %d ms (want 0 and at most 30000):\n%s", code, l.QueueMs, out)
		}
		t.Logf("the heavy run after the kill: queued %d ms, whole run %s", l.QueueMs, took.Round(time.Second))
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			if syscall.Kill(-pgid, 0) != nil {
				pgidGone = true
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("the orphaned process group %d still runs after the next heavy run", pgid)
				break
			}
		}
		c.clean(t)
	})

	t.Run("Docker refuses the container", func(t *testing.T) {
		// There is no test-only hook in idem to make Docker refuse a container, and none was added. The first soak
		// run showed that `weight: {mem: 1k}` does not do it (the job passed: the memory limit is not passed as
		// asked), so this case cannot run as written. The refusal path (a container that did not start is not
		// tested, exit 2) is covered by the docker tests of docker.StartError.
		t.Skip("no way to make Docker refuse a container without a test-only hook in idem")
		c := s.newCase(t, soakUser(5*time.Minute))
		r := c.repo(2*time.Minute, "  tiny:\n    heavy: false\n    weight: {mem: 1k}\n    steps:\n      - run: 'echo never runs'\n")
		code, out, _ := r.start().wait()
		if code != 2 {
			t.Errorf("want not tested, exit 2: exit %d:\n%s", code, out)
		}
		if p := r.store().ReadPass(r.mustGit("rev-parse", "HEAD")); p != nil {
			t.Errorf("a pass record exists for a run whose container Docker refused")
		}
		c.clean(t)
	})
}
