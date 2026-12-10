package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sched"
)

const gonePID = 1 << 30

// writeLease writes a lease file as a scheduler would, held by pid.
func writeLease(t *testing.T, state, id, run string, pid int) string {
	t.Helper()
	dir := filepath.Join(state, "sched", "leases")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rec, _ := json.Marshal(struct {
		Lease  sched.Lease
		Holder lock.Holder
		Beat   time.Time
	}{
		Lease:  sched.Lease{ID: id, Repo: "alpha", Job: "e2e", Place: sched.InVM, Lane: sched.Light, Weight: sched.Pool{Mem: 1 << 30}, Admitted: now},
		Holder: lock.Holder{PID: pid, RunID: run, Repo: "alpha", Job: "e2e", Since: now},
		Beat:   now,
	})
	p := filepath.Join(dir, id+".json")
	if err := os.WriteFile(p, rec, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// recordingDocker lists one dead and one live container and volume, with the labels idem sets, and records what is
// removed. `ps -q` (is a run's container still running) finds none.
func recordingDocker(t *testing.T) (*docker.CLI, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "removed")
	live := os.Getpid()
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
ps)
  case "$2" in
  -q) ;;
  *) printf 'c-dead\ttest\trun-dead\t%d\nc-live\ttest\trun-live\t%d\nc-cache\ttest\t\t%d\n' ;;
  esac ;;
volume)
  case "$2" in
  ls) printf 'v-dead\ttest\trun-dead\t%d\nv-live\ttest\trun-live\t%d\n' ;;
  rm) echo "volume $4" >> %s ;;
  esac ;;
rm) echo "container $4" >> %s ;;
esac
`, gonePID, live, gonePID, gonePID, live, log, log)
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &docker.CLI{Bin: bin, Host: "test"}, log
}

// A restarted hub has a new pid: what the old one left (containers, volumes, leases) goes, and what a live idem owns
// stays.
func TestRecoverStateReapsDeadPidsOnly(t *testing.T) {
	d, log := recordingDocker(t)
	state := t.TempDir()
	deadLease := writeLease(t, state, "dead", "run-dead", gonePID)
	liveLease := writeLease(t, state, "live", "run-live", os.Getpid())

	n, err := RecoverState(context.Background(), d, state)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(log)
	removed := string(got)
	for _, want := range []string{"container c-dead", "volume v-dead"} {
		if !strings.Contains(removed, want) {
			t.Errorf("not removed: %s\n%s", want, removed)
		}
	}
	for _, keep := range []string{"c-live", "v-live", "c-cache"} {
		if strings.Contains(removed, keep) {
			t.Errorf("a live idem's or a cache object was removed: %s\n%s", keep, removed)
		}
	}
	if n != 2 {
		t.Errorf("reaped %d, want 2", n)
	}
	if _, err := os.Stat(deadLease); err == nil {
		t.Error("the dead pid's lease is still there")
	}
	if _, err := os.Stat(liveLease); err != nil {
		t.Error("a live idem's lease was removed")
	}
}

// With no state yet (a first start) there is nothing to clear and nothing fails.
func TestRecoverStateOnAnEmptyStateDir(t *testing.T) {
	d, _ := recordingDocker(t)
	if _, err := RecoverState(context.Background(), d, filepath.Join(t.TempDir(), "none")); err != nil {
		t.Fatal(err)
	}
}
