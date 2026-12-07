package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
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
	if len(ls) != 1 || ls[0].Job != "e2e" || ls[0].WeightCPU != 3 || ls[0].WeightMem != 2<<30 || ls[0].Outcome != "pass" {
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
		{"heavy with day timeout", true, "1d", true, 24 * time.Hour, ""},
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
