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

func TestQueuedRunsCarriesWhyFloorAndAsk(t *testing.T) {
	state := t.TempDir()
	a := &App{Repo: &git.Repo{Dir: "/work/gamma"}, StateDir: state, Docker: &docker.CLI{Bin: "/nonexistent/docker"}}
	st := sched.Store{Dir: filepath.Join(state, "sched"), Sample: func(context.Context) (sched.Sample, error) { return sched.Sample{}, nil },
		Spacing: time.Millisecond, PollMin: 5 * time.Millisecond, PollMax: 10 * time.Millisecond}
	hold, _ := st.Register(lock.Holder{PID: os.Getpid(), RunID: "x"}, sched.OnHost, sched.Pool{CPU: 1})
	defer hold.Release()
	tk, err := st.TicketForAsk(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r", Repo: "gamma", Sha: "abcdef0123", Job: "e2e"}, sched.InVM, sched.Pool{CPU: 9, Mem: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	// The waiter writes its ticket files until it returns: wait for it, or TempDir's cleanup can race those writes.
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		_, _ = st.AdmitAs(ctx, tk, sched.InVM, sched.Pool{CPU: 9, Mem: 1 << 30}, func(sched.Sample, []sched.Lease) sched.Decision {
			return sched.Decision{Kind: sched.KindCPU, Floor: 2.25, Why: "host cpu: 1.4 cores free, needs at least 2.3 (asks 9.0)"}
		}, nil)
	}()
	var q []load.WaiterView
	for i := 0; i < 400; i++ {
		if q = a.QueuedRuns(); len(q) == 1 && q[0].Why != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(q) != 1 || q[0].Why != "host cpu: 1.4 cores free, needs at least 2.3 (asks 9.0)" || q[0].FloorCPU != 2.25 || q[0].AskCPU != 9 || q[0].Job != "e2e" {
		t.Errorf("%+v", q)
	}
}

func TestWithSchedRecordsAskGrantAndQueue(t *testing.T) {
	take := func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: 32 << 30}, Host: sched.Pool{CPU: 3.2, Mem: 10 << 30},
			VMCap: sched.Pool{CPU: 12, Mem: 17 << 30}, MemPressure: 2}, nil
	}
	dir := t.TempDir()
	m := &load.Monitor{Mode: userconfig.Enforce, Store: sched.Store{Dir: dir + "/sched", Sample: take, Spacing: time.Millisecond, PollMin: 5 * time.Millisecond, PollMax: 10 * time.Millisecond},
		MetricsDir: dir + "/metrics", Repo: "gamma", RunID: "R1", Take: take}
	job := &config.Job{Name: "e2e", Weight: &config.Weight{CPU: 9, Mem: 4 << 30}}
	slot, err := m.Enter(context.Background(), job, false, nil)
	if err != nil || slot == nil {
		t.Fatal(slot, err)
	}
	slot.Done(load.JobEnd{OK: true})
	j := withSched(record.JobRec{Name: "e2e", OK: true}, m)
	if j.AskCPU != 9 || j.GrantCPU != 7 || j.OtherCPU != 3.2 {
		t.Errorf("%+v", j)
	}
	if got := withSched(record.JobRec{Name: "never"}, m); got.AskCPU != 0 || got.GrantCPU != 0 {
		t.Errorf("a job with no slot: %+v", got)
	}
}
