package app

import (
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/sample"
	"github.com/koficodedat/idem/internal/sched"
)

// A hub gives every run the same machine poll; a sync run, none, and so polls alone.
func TestRunMonitorUsesTheSharedPoll(t *testing.T) {
	r, _ := hubRepo(t, map[string]string{".idem.yml": hubConfig})
	a := ForRepo(r, io.Discard, nil, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := &config.Config{}
	if m := a.runMonitor("R0", "abc", c, RunOptions{}); m.Shared != nil {
		t.Error("a sync run's monitor shares a poll")
	}
	var takes atomic.Int32
	shared := load.NewShared(
		func(context.Context) (sched.Sample, error) { takes.Add(1); return sched.Sample{}, nil },
		func(context.Context) ([]sample.RunStat, error) { return nil, nil })
	m1 := a.runMonitor("R1", "abc", c, RunOptions{Shared: shared})
	m2 := a.runMonitor("R2", "abc", c, RunOptions{Shared: shared})
	if m1.Shared != shared || m2.Shared != shared || m1.Store.Readings != shared.Readings || m2.Store.Readings != shared.Readings {
		t.Fatalf("the runs do not share one poll and one set of readings")
	}
	// What a run's waiters ask for comes through the cache too: two runs, one machine sample.
	if _, err := m1.Store.Sample(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.Store.Sample(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := takes.Load(); n != 1 {
		t.Errorf("%d machine samples for two runs' waiters, want 1", n)
	}
}

func TestNewSharedSamplerReadsTheMachine(t *testing.T) {
	s := NewSharedSampler(t.TempDir(), "")
	if s == nil || s.Readings == nil {
		t.Fatalf("shared sampler %+v", s)
	}
}
