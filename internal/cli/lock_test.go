package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

func TestLockRunsCommandAndForwardsExitCode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "e2e", "--", "sh", "-c", "echo inside; exit 7"}, &out, &errOut); code != 7 {
		t.Fatalf("exit %d, want 7 (stderr %q)", code, errOut.String())
	}
	if out.String() != "inside\n" {
		t.Errorf("stdout %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(LockDir(), "e2e.lock")); !os.IsNotExist(err) {
		t.Error("lock not released after the command")
	}
	if code := Execute([]string{"lock", "e2e", "true"}, &out, &errOut); code != ExitUsage {
		t.Errorf("missing --: exit %d", code)
	}
}

func TestHolderAliveRules(t *testing.T) {
	dead := 1 << 30
	unreachable := &docker.CLI{Bin: "/nonexistent/docker"}
	if HolderAlive(unreachable)(lock.Holder{PID: dead, RunID: "r"}) {
		t.Error("a dead holder counted as alive because docker is unreachable")
	}
	if !HolderAlive(nil)(lock.Holder{PID: os.Getpid()}) {
		t.Error("live pid counted as dead")
	}
	if !HolderAlive(nil)(lock.Holder{PID: dead, PGID: syscall.Getpgrp()}) {
		t.Error("holder with a live process group counted as dead")
	}
}

func TestLockHeldUntilDescendantsExit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	// The leader exits at once and leaves a background child; idem lock must not return while it runs.
	start := time.Now()
	code := Execute([]string{"lock", "e2e", "--", "sh", "-c", "(trap '' TERM; sleep 2) >/dev/null 2>&1 & exit 0"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if time.Since(start) < 1500*time.Millisecond {
		t.Errorf("returned after %s, before the background child ended", time.Since(start))
	}
}

func TestLockCountsTheCommandOnTheMachine(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // no user config: the default, observe
	var out, errOut bytes.Buffer
	code := Execute([]string{"lock", "e2e", "--cpu", "3", "--mem", "2g", "--", "sh", "-c", "exit 0"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	ls, _ := metrics.Read(filepath.Join(state, "idem", "metrics"), time.Now().Add(-time.Hour))
	if len(ls) != 1 || ls[0].Job != "e2e" || ls[0].WeightCPU != 0 || ls[0].WeightMem != 2<<30 || ls[0].Outcome != "pass" {
		t.Errorf("metrics: %+v", ls)
	}
	if es, _ := os.ReadDir(filepath.Join(state, "idem", "sched", "leases")); len(es) != 0 {
		t.Errorf("lease left behind: %v", es)
	}
}

// The command's line records its facts (design §4.8.9): its own exit code, the network, and a lane. A failing
// command is a failure.
func TestLockLineRecordsTheCommandsExit(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "e2e", "--", "sh", "-c", "exit 7"}, &out, &errOut); code != 7 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	ls, _ := metrics.Read(filepath.Join(state, "idem", "metrics"), time.Now().Add(-time.Hour))
	if len(ls) != 1 || ls[0].Exit == nil || *ls[0].Exit != 7 || !ls[0].Net || ls[0].Lane == "" || !ls[0].Native || ls[0].Outcome != "gate" {
		t.Errorf("metrics: %+v", ls)
	}
}

// A command a signal killed that idem did not send failed by itself: its line records the exit Go reports (-1), as a
// job's step does natively, so the line judges a failure and not a not-tested run.
func TestLockLineRecordsACommandKilledBySignal(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "e2e", "--", "sh", "-c", "kill -ABRT $$"}, &out, &errOut); code == 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	ls, _ := metrics.Read(filepath.Join(state, "idem", "metrics"), time.Now().Add(-time.Hour))
	if len(ls) != 1 || ls[0].Exit == nil || *ls[0].Exit != -1 || ls[0].Stop != "" || ls[0].Outcome != "gate" {
		t.Errorf("metrics: %+v", ls)
	}
}

func TestLockOffTouchesNothingExtra(t *testing.T) {
	state := t.TempDir()
	cfg := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	_ = os.MkdirAll(filepath.Join(cfg, "idem"), 0o755)
	_ = os.WriteFile(filepath.Join(cfg, "idem", "config.yml"), []byte("scheduler: off\n"), 0o644)
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "e2e", "--", "true"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	for _, d := range []string{"metrics", "sched"} {
		if _, err := os.Stat(filepath.Join(state, "idem", d)); err == nil {
			t.Errorf("%s created while the scheduler is off", d)
		}
	}
}

func TestLockBadCPUExitsBeforeTheNote(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "e2e", "--cpu", "0", "--", "true"}, &out, &errOut); code != ExitUsage {
		t.Errorf("exit %d, want %d", code, ExitUsage)
	}
	if strings.Contains(errOut.String(), "ignored") {
		t.Errorf("note printed for a rejected --cpu: %q", errOut.String())
	}
}

func TestLockRejectsBadWeights(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	for _, args := range [][]string{
		{"lock", "e2e", "--cpu", "0", "--", "true"},
		{"lock", "e2e", "--mem", "lots", "--", "true"},
	} {
		if code := Execute(args, &out, &errOut); code != ExitUsage {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

func TestLockCPUIsIgnoredWithANote(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "x", "--cpu", "4", "--", "true"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if n := strings.Count(errOut.String(), "--cpu is ignored since 0.4"); n != 1 {
		t.Errorf("the note appeared %d times, want once: %q", n, errOut.String())
	}
}

func TestLockOptions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		heavy       bool
		timeout     string
		wantHeavy   bool
		wantTimeout time.Duration
		wantErr     string
	}{
		{"plain", false, "", false, 0, ""},
		{"heavy default timeout", true, "", true, 5 * time.Minute, ""},
		{"heavy with timeout", true, "90s", true, 90 * time.Second, ""},
		// A heavy holder older than 6 h reads as stale (lock.PIDReuse): its lock and lease would be dropped while the
		// command still ran.
		{"heavy with day timeout", true, "1d", false, 0, "--timeout 1d: with --heavy it must be under 6h"},
		{"heavy with 8h timeout", true, "8h", false, 0, "--timeout 8h: with --heavy it must be under 6h"},
		{"heavy with 6h timeout", true, "6h", false, 0, "--timeout 6h: with --heavy it must be under 6h"},
		{"heavy with 5h59m timeout", true, "5h59m", true, 5*time.Hour + 59*time.Minute, ""},
		{"timeout needs heavy", false, "1m", false, 0, "--timeout is only for --heavy"},
		{"bad timeout", true, "soon", false, 0, "--timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := newLockOptions(tc.heavy, tc.timeout)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Heavy != tc.wantHeavy || got.Timeout != tc.wantTimeout {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// Design §4.8.7: at its timeout `idem lock --heavy` stops the command's whole process group (a child it left
// included) and exits 3. The line records the stop.
func TestHeavyLockTimesOut(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a timeout")
	}
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // observe: the command is admitted at once
	pidFile := filepath.Join(t.TempDir(), "pid")
	var out, errOut bytes.Buffer
	start := time.Now()
	code := Execute([]string{"lock", "x", "--heavy", "--timeout", "1s", "--", "sh", "-c", `echo $$ > "$0"; sleep 30 & sleep 30`, pidFile}, &out, &errOut)
	if code != ExitRefused {
		t.Fatalf("exit %d, want %d: %s", code, ExitRefused, errOut.String())
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("took %s to stop at a 1s timeout", took)
	}
	if !strings.Contains(errOut.String(), "x: stopped at its 1s timeout (--timeout)") {
		t.Errorf("stderr %q", errOut.String())
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pgid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pgid <= 0 || syscall.Kill(-pgid, 0) == nil {
		t.Errorf("the command's group %d still has a member", pgid)
	}
	ls, _ := metrics.Read(filepath.Join(state, "idem", "metrics"), time.Now().Add(-time.Hour))
	if len(ls) != 1 || ls[0].Stop != "timeout" || ls[0].Lane != "heavy" || ls[0].Exit != nil {
		t.Errorf("metrics: %+v", ls)
	}
	if _, err := os.Stat(filepath.Join(LockDir(), "x.lock")); !os.IsNotExist(err) {
		t.Error("lock not released after the timeout")
	}
}

// awaitPGID is a shell loop the command runs first: it waits until idem has recorded the command's process group in
// both the lease and the lock, then copies them to dir for the test to read.
const awaitPGID = `for i in $(seq 200); do grep -qs '"pgid"' "$1"/idem/sched/leases/*.json && grep -qs '"pgid"' "$1"/idem/locks/x.lock && break; sleep 0.05; done; ` +
	`cp "$1"/idem/sched/leases/*.json "$2"/lease.json; cp "$1"/idem/locks/x.lock "$2"/lock.json`

// Design §4.8.7: `idem lock --heavy` takes the heavy lane, and records its command's process group in the lease
// and the lock, which mark it heavy; a plain `idem lock` takes a light lease.
func TestLockHeavyTakesTheHeavySlot(t *testing.T) {
	for _, tc := range []struct {
		args []string
		lane string
	}{{[]string{"--heavy"}, "heavy"}, {nil, "light"}} {
		state := t.TempDir()
		t.Setenv("XDG_STATE_HOME", state)
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		dir := t.TempDir()
		var out, errOut bytes.Buffer
		args := append(append([]string{"lock", "x"}, tc.args...), "--", "sh", "-c", awaitPGID, "sh", state, dir)
		if code := Execute(args, &out, &errOut); code != 0 {
			t.Fatalf("%v: exit %d: %s", tc.args, code, errOut.String())
		}
		var lease struct {
			Lease  struct{ Lane string }
			Holder lock.Holder
		}
		var held lock.Holder
		for f, v := range map[string]any{"lease.json": &lease, "lock.json": &held} {
			b, err := os.ReadFile(filepath.Join(dir, f))
			if err != nil {
				t.Fatalf("%v: %v", tc.args, err)
			}
			if err := json.Unmarshal(b, v); err != nil {
				t.Fatalf("%v: %s: %v", tc.args, f, err)
			}
		}
		heavy := tc.lane == "heavy"
		if lease.Lease.Lane != tc.lane || lease.Holder.PGID <= 0 {
			t.Errorf("%v: lease lane %q pgid %d", tc.args, lease.Lease.Lane, lease.Holder.PGID)
		}
		if held.PGID != lease.Holder.PGID || held.Heavy != heavy {
			t.Errorf("%v: lock %+v", tc.args, held)
		}
	}
}

// cliArgsEnv makes the test binary run the idem CLI with these JSON-encoded arguments instead of the tests: a real
// `idem lock` process a test can kill.
const cliArgsEnv = "IDEM_CLI_TEST_ARGS"

func TestMain(m *testing.M) {
	if raw := os.Getenv(cliArgsEnv); raw != "" {
		var args []string
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			os.Exit(ExitUsage)
		}
		os.Exit(Execute(args, os.Stdout, os.Stderr))
	}
	// `idem lock` and `idem run --native` look for the hub's socket in the state directory. No test may reach the real hub.
	dir, err := os.MkdirTemp("", "idem-cli-state-")
	if err != nil {
		panic(err)
	}
	os.Setenv("IDEM_STATE_DIR", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// Design §4.8.3, §4.8.7: an `idem lock --heavy` killed outright (SIGKILL: no cleanup) leaves its command's process
// group running and its heavy lease behind. Its lease is stale whatever the group does; the next heavy waiter stops
// the group and takes the slot, and the lock is then free.
func TestKilledHeavyHolderFreesTheSlot(t *testing.T) {
	if testing.Short() {
		t.Skip("starts an idem process")
	}
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // observe: the holder is admitted at once
	pidFile := filepath.Join(t.TempDir(), "pid")
	args, _ := json.Marshal([]string{"lock", "x", "--heavy", "--timeout", "10m", "--", "sh", "-c", `echo $$ > "$0"; exec sleep 60`, pidFile})
	holder := exec.Command(os.Args[0], "-test.run=^$")
	holder.Env = append(os.Environ(), cliArgsEnv+"="+string(args))
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = holder.Wait(); close(exited) }()
	t.Cleanup(func() { _ = holder.Process.Kill(); <-exited })

	// Wait until the holder has recorded its command's group in its lease.
	leases := filepath.Join(state, "idem", "sched", "leases")
	pgid := 0
	for deadline := time.Now().Add(20 * time.Second); pgid == 0 && time.Now().Before(deadline); {
		es, _ := os.ReadDir(leases)
		for _, e := range es {
			var rec struct{ Holder lock.Holder }
			if b, err := os.ReadFile(filepath.Join(leases, e.Name())); err == nil && json.Unmarshal(b, &rec) == nil {
				pgid = rec.Holder.PGID
			}
		}
		if pgid == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if pgid == 0 {
		t.Fatal("the holder never recorded its command's process group")
	}
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	_ = holder.Process.Kill()
	<-exited
	if syscall.Kill(-pgid, 0) != nil {
		t.Fatal("fixture: the command's group died with idem")
	}

	take := func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, VMCap: sched.Pool{CPU: 12, Mem: 16 << 30}, MemPressure: 2}, nil
	}
	m := &load.Monitor{Mode: userconfig.Enforce, MetricsDir: t.TempDir(), Repo: "beta", RunID: "R", Take: take, Queue: 30 * time.Second, Ceiling: 0.85, Now: time.Now,
		Store: sched.Store{Dir: filepath.Join(state, "idem", "sched"), Alive: HolderAlive(nil), Sample: take, Spacing: time.Millisecond, PollMin: 5 * time.Millisecond, PollMax: 20 * time.Millisecond}}
	heavy := true
	slot, err := m.Enter(context.Background(), &config.Job{Name: "e2e", Heavy: &heavy}, true, nil)
	if err != nil || slot == nil {
		t.Fatalf("the heavy waiter was not admitted: %v", err)
	}
	slot.Done(load.JobEnd{OK: true})
	// A killed group stays signalable until its new parent (init) reaps it, which is not instant on macOS.
	gone := false
	for deadline := time.Now().Add(30 * time.Second); !gone && time.Now().Before(deadline); {
		// The group's leader is the command (sh execs sleep). A zombie is dead but may stay signalable for long.
		if gone = !lock.PIDAlive(pgid); !gone {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !gone {
		t.Error("the killed holder's command still runs")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := lock.Acquire(ctx, LockDir(), "x", lock.Holder{PID: os.Getpid(), RunID: "me"}, HolderAlive(nil), nil)
	if err != nil {
		t.Fatalf("the lock is still held: %v", err)
	}
	release()
}

func TestLockTimeoutWithoutHeavyIsUsage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "x", "--timeout", "1m", "--", "true"}, &out, &errOut); code != ExitUsage {
		t.Errorf("exit %d, want %d", code, ExitUsage)
	}
	if code := Execute([]string{"lock", "x", "--heavy", "--", "true"}, &out, &errOut); code != 0 {
		t.Errorf("--heavy alone: exit %d: %s", code, errOut.String())
	}
}
