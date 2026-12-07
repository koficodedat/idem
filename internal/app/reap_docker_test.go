//go:build docker

package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sched"
)

// Design §4.8.3, "A holder that is gone": an idem killed outright leaves its heavy container running and its lease
// behind. The lease is not stale (its container runs), so it holds the heavy slot. The next heavy waiter reaps the
// gone run's containers through Docker and takes the slot. This is the container-holder side of
// TestKilledHeavyHolderFreesTheSlot (internal/cli).
func TestKilledContainerHolderFreesTheSlot(t *testing.T) {
	dockerPlatform(t)
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	if err := os.MkdirAll(filepath.Join(cfg, "idem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "idem", "config.yml"), []byte("scheduler: enforce\nqueue: 20s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gone := 1 << 30
	id := strconv.FormatInt(time.Now().UnixNano(), 36)
	run := "reap" + id
	d := &docker.CLI{Host: "idem-test-" + id}
	name := "idem-" + run + "-e2e"
	labels := docker.LabelArgs(map[string]string{docker.LabelHost: d.Host, docker.LabelRun: run, docker.LabelPID: "1073741824"})
	if out, err := exec.Command("docker", append(append([]string{"run", "--detach", "--name", name}, labels...), "busybox@"+busyboxIndex, "sleep", "60")...).CombinedOutput(); err != nil {
		t.Fatalf("docker run: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })

	state := t.TempDir()
	leases := filepath.Join(state, "sched", "leases")
	if err := os.MkdirAll(leases, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rec, _ := json.Marshal(struct {
		Lease  sched.Lease
		Holder lock.Holder
		Beat   time.Time
	}{
		Lease:  sched.Lease{ID: "gone", Repo: "beta", Job: "e2e", Place: sched.InVM, Lane: sched.Heavy, Quota: 10.2, Weight: sched.Pool{CPU: 10.2, Mem: 1 << 30}, Admitted: now},
		Holder: lock.Holder{PID: gone, RunID: run, Repo: "beta", Job: "e2e", Since: now},
		Beat:   now,
	})
	if err := os.WriteFile(filepath.Join(leases, "gone.json"), rec, 0o644); err != nil {
		t.Fatal(err)
	}

	take := func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, VMCap: sched.Pool{CPU: 12, Mem: 16 << 30}, MemPressure: 2}, nil
	}
	m := NewMonitor(MonitorSpec{StateDir: state, Repo: "gamma", RunID: "R", Alive: holderAlive(d), Now: time.Now, Sample: take, ReapRun: ReapWith(d)})
	if orphans := m.Store.Orphans(); len(orphans) != 1 || orphans[0].Holder.RunID != run {
		t.Fatalf("fixture: orphans %+v", orphans)
	}
	heavy := true
	slot, err := m.Enter(context.Background(), &config.Job{Name: "e2e", Heavy: &heavy, Weight: &config.Weight{Mem: 1 << 30}}, false, nil)
	if err != nil || slot == nil {
		t.Fatalf("the heavy waiter was not admitted: %v", err)
	}
	slot.Done(load.JobEnd{OK: true})
	if running, _ := d.RunningForRun(context.Background(), run); running {
		t.Error("the gone run's container still runs")
	}
}
