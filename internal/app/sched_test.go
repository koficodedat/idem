package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/record"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

func TestQueuedRunsFiltersByRepoButKeepsTheGlobalPosition(t *testing.T) {
	state := t.TempDir()
	a := &App{Repo: &git.Repo{Dir: "/work/gamma"}, StateDir: state, Docker: &docker.CLI{Bin: "/nonexistent/docker"}}
	st := sched.Store{Dir: filepath.Join(state, "sched")}
	for i, repo := range []string{"delta", "gamma", "beta", "gamma"} {
		if _, err := st.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: string(rune('a' + i)), Repo: repo, Sha: "abcdef0123"}); err != nil {
			t.Fatal(err)
		}
	}
	q := a.QueuedRuns()
	if len(q) != 2 || q[0].Position != 2 || q[1].Position != 4 || q[0].Repo != "gamma" {
		t.Errorf("%+v", q)
	}
}

// The monitor takes the heavy lane's width from the user config, and a waiter reaps a gone holder's containers by its
// run (design §4.8.3, "A holder that is gone").
func TestMonitorTakesTheLaneWidthAndReapsByRun(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	if err := os.MkdirAll(filepath.Join(cfg, "idem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "idem", "config.yml"), []byte("scheduler: enforce\nheavy-lane: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var reaped []string
	m := NewMonitor(MonitorSpec{StateDir: t.TempDir(), RunID: "R1", ReapRun: func(_ context.Context, run string) { reaped = append(reaped, run) }})
	if m.HeavyLane != 3 {
		t.Errorf("heavy lane %d, want 3", m.HeavyLane)
	}
	if m.Store.Reap == nil {
		t.Fatal("no reap hook")
	}
	m.Store.Reap(context.Background(), sched.Orphan{Holder: lock.Holder{RunID: "gone"}})
	if len(reaped) != 1 || reaped[0] != "gone" {
		t.Errorf("reaped %q, want the gone holder's run", reaped)
	}
	if NewMonitor(MonitorSpec{StateDir: t.TempDir()}).Store.Reap != nil {
		t.Error("a reap hook with nothing to reap with")
	}
}

// The monitor's poller and the run's waiters share one place for the newest reading (design §4.8.3), so a waiter can
// decide on the poller's reading instead of sampling again.
func TestMonitorSharesItsReadingsWithItsWaiters(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if NewMonitor(MonitorSpec{StateDir: t.TempDir(), RunID: "R1"}).Store.Readings == nil {
		t.Error("the monitor keeps no readings for its waiters")
	}
}

// A heavy waiter's view says its lane and its place in that lane, not only in the whole queue.
func TestQueuedRunsCarriesTheLaneAndThePositionInIt(t *testing.T) {
	state := t.TempDir()
	a := &App{Repo: &git.Repo{Dir: "/work/gamma"}, StateDir: state, Docker: &docker.CLI{Bin: "/nonexistent/docker"}}
	st := sched.Store{Dir: filepath.Join(state, "sched")}
	for i, c := range []struct {
		repo string
		lane sched.Lane
	}{{"delta", sched.Light}, {"beta", sched.Heavy}, {"gamma", sched.Heavy}, {"gamma", sched.Light}} {
		if _, err := st.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: string(rune('a' + i)), Repo: c.repo, Sha: "abcdef0123"}, sched.InVM, c.lane, 1<<30); err != nil {
			t.Fatal(err)
		}
	}
	q := a.QueuedRuns()
	if len(q) != 2 || q[0].Lane != "heavy" || q[0].Position != 3 || q[0].LanePosition != 2 || q[1].Lane != "light" || q[1].Position != 4 || q[1].LanePosition != 2 {
		t.Errorf("%+v", q)
	}
}

func TestQueuedRunsCarriesWhy(t *testing.T) {
	state := t.TempDir()
	a := &App{Repo: &git.Repo{Dir: "/work/gamma"}, StateDir: state, Docker: &docker.CLI{Bin: "/nonexistent/docker"}}
	st := sched.Store{Dir: filepath.Join(state, "sched"), Sample: func(context.Context) (sched.Sample, error) { return sched.Sample{}, nil },
		Spacing: time.Millisecond, PollMin: 5 * time.Millisecond, PollMax: 10 * time.Millisecond}
	tk, err := st.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r", Repo: "gamma", Sha: "abcdef0123", Job: "e2e"}, sched.InVM, sched.Light, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	// The waiter writes its ticket files until it returns: wait for it, or TempDir's cleanup can race those writes.
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		_, _ = st.AdmitAs(ctx, tk, sched.InVM, sched.Pool{Mem: 1 << 30}, func(sched.Sample, []sched.Lease) sched.Decision {
			return sched.Decision{Kind: sched.KindMem, Why: "host mem: 30.0 GiB in use + 1.0 GiB wanted is over the 85% ceiling (27.2 GiB)"}
		}, nil)
	}()
	var q []load.WaiterView
	for i := 0; i < 400; i++ {
		if q = a.QueuedRuns(); len(q) == 1 && q[0].Why != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(q) != 1 || q[0].Why != "host mem: 30.0 GiB in use + 1.0 GiB wanted is over the 85% ceiling (27.2 GiB)" || q[0].Job != "e2e" {
		t.Errorf("%+v", q)
	}
}

func TestWithSchedRecordsLaneQuotaAndQueue(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, Host: sched.Pool{CPU: 3.2, Mem: 10 << 30},
			VMCap: sched.Pool{CPU: 12, Mem: 17 << 30}, MemPressure: 2}, nil
	}
	dir := t.TempDir()
	m := &load.Monitor{Mode: userconfig.Enforce, Store: sched.Store{Dir: dir + "/sched", Sample: take, Spacing: time.Millisecond, PollMin: 5 * time.Millisecond, PollMax: 10 * time.Millisecond},
		MetricsDir: dir + "/metrics", Repo: "gamma", RunID: "R1", Take: take}
	heavy := true
	for _, job := range []*config.Job{{Name: "e2e", Heavy: &heavy, Weight: &config.Weight{CPU: 9, Mem: 4 << 30}}, {Name: "unit", Weight: &config.Weight{CPU: 9, Mem: 4 << 30}}} {
		slot, err := m.Enter(context.Background(), job, false, nil)
		if err != nil || slot == nil {
			t.Fatal(slot, err)
		}
		slot.Done(load.JobEnd{OK: true})
	}
	// The record's quotaCpu is the --cpus the container ran under: the heavy quota, 85% of the VM's 12 cores.
	if j := withSched(record.JobRec{Name: "e2e", OK: true}, m); j.Lane != "heavy" || j.QuotaCPU != 10.2 || j.IdemCPUs != 7 || j.OtherCPU != 3.2 {
		t.Errorf("heavy: %+v", j)
	}
	if j := withSched(record.JobRec{Name: "unit", OK: true}, m); j.Lane != "light" || j.QuotaCPU != 0 || j.OtherCPU != 3.2 {
		t.Errorf("light: %+v", j)
	}
	if got := withSched(record.JobRec{Name: "never"}, m); got.Lane != "" || got.QuotaCPU != 0 || got.IdemCPUs != 0 {
		t.Errorf("a job with no slot: %+v", got)
	}
}
