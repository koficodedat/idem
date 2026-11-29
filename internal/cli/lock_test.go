package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/lock"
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
