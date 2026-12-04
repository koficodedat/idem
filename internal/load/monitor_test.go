package load

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sample"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

const gib = 1 << 30

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func idle() sched.Sample {
	return sched.Sample{At: t0, HostCap: sched.Pool{CPU: 12, Mem: 32 * gib}, Host: sched.Pool{CPU: 2, Mem: 10 * gib},
		VMCap: sched.Pool{CPU: 12, Mem: 17 * gib}, MemPressure: 2, Load1: 3}
}

func busyHost() sched.Sample {
	s := idle()
	s.Host = sched.Pool{CPU: 11.5, Mem: 30 * gib}
	return s
}

func newMon(t *testing.T, take func(context.Context) (sched.Sample, error), stats func(context.Context) ([]sample.RunStat, error)) *Monitor {
	dir := t.TempDir()
	return &Monitor{
		Mode: userconfig.Observe, Store: sched.Store{Dir: dir + "/sched"}, MetricsDir: dir + "/metrics",
		Repo: "gamma", Sha: "abc", RunID: "R1", Idem: "0.9.0", Take: take, Stats: stats,
		Now: func() time.Time { return t0 }, Poll: 10 * time.Millisecond,
	}
}

// warm starts sampling and waits for the first reading, as a run does while it sets up before its first job.
func warm(t *testing.T, m *Monitor) *Monitor {
	t.Helper()
	m.Start()
	for i := 0; i < 200; i++ {
		m.mu.Lock()
		ok := m.haveLast
		m.mu.Unlock()
		if ok {
			return m
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no first sample")
	return m
}

func job(name string) *config.Job { return &config.Job{Name: name} }

func lines(t *testing.T, m *Monitor) []metrics.Line {
	t.Helper()
	ls, err := metrics.Read(m.MetricsDir, t0.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return ls
}

func TestObserveNeverDelaysButRecordsWhatEnforceWouldDo(t *testing.T) {
	m := warm(t, newMon(t, func(context.Context) (sched.Sample, error) { return busyHost(), nil }, nil))
	start := time.Now()
	s, err := m.Enter(context.Background(), &config.Job{Name: "e2e", Weight: &config.Weight{CPU: 4, Mem: 8 * gib}}, false, nil)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	if time.Since(start) > time.Second {
		t.Error("observe waited")
	}
	if n := len(m.Store.Leases()); n != 1 {
		t.Errorf("leases = %d", n)
	}
	s.Done(JobEnd{OK: true})
	if n := len(m.Store.Leases()); n != 0 {
		t.Errorf("lease left: %d", n)
	}
	ls := lines(t, m)
	if len(ls) != 1 {
		t.Fatalf("%+v", ls)
	}
	l := ls[0]
	if l.WouldDelay == "" || l.WeightCPU != 4 || l.WeightMem != 8*gib || l.Repo != "gamma" || l.Job != "e2e" || l.Mode != "observe" {
		t.Errorf("%+v", l)
	}
	if l.Outcome != sched.OutcomePass || l.HostMem < 0.9 || l.Load1 != 3 || l.MemPressure != 2 {
		t.Errorf("%+v", l)
	}
}

func TestQuietMachineWouldNotDelay(t *testing.T) {
	m := warm(t, newMon(t, func(context.Context) (sched.Sample, error) { return idle(), nil }, nil))
	s, _ := m.Enter(context.Background(), job("lint"), false, nil)
	s.Done(JobEnd{OK: true})
	if l := lines(t, m)[0]; l.WouldDelay != "" || l.WeightCPU != DefaultWeight.CPU {
		t.Errorf("%+v", l)
	}
}

func TestPeaksMatchOnlyTheJobsOwnContainers(t *testing.T) {
	stats := func(context.Context) ([]sample.RunStat, error) {
		return []sample.RunStat{
			{ContainerStat: sample.ContainerStat{Name: "idem-R1-a-0", CPU: 1.5, Mem: 2 * gib}, Run: "R1"},
			{ContainerStat: sample.ContainerStat{Name: "idem-R1-a-1", CPU: 0.5, Mem: 1 * gib}, Run: "R1"},
			{ContainerStat: sample.ContainerStat{Name: "idem-R1-a-b-0", CPU: 7, Mem: 9 * gib}, Run: "R1"}, // another job, "a-b"
			{ContainerStat: sample.ContainerStat{Name: "unrelated", CPU: 5, Mem: 5 * gib}},
		}, nil
	}
	m := newMon(t, nil, stats)
	s, _ := m.Enter(context.Background(), job("a"), false, nil)
	time.Sleep(80 * time.Millisecond)
	s.Done(JobEnd{OK: true})
	m.Finish(RunEnd{OK: true, Passed: 1, Total: 1})
	l := lines(t, m)[0]
	if l.PeakCPU != 2 || l.PeakMem != 3*gib {
		t.Errorf("peak = %v / %d, want 2 / %d", l.PeakCPU, l.PeakMem, int64(3*gib))
	}
}

func TestWeightIsLearnedFromHistoryAndDeclaredWins(t *testing.T) {
	m := newMon(t, nil, nil)
	for i := 1; i <= 10; i++ { // peaks 1..10 cores, 1..10 GiB: the p90 is 9
		_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", PeakCPU: float64(i), PeakMem: int64(i) * gib, At: t0.Add(-time.Duration(i) * time.Hour)}, t0)
	}
	_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "other", Job: "e2e", PeakCPU: 99, PeakMem: 99 * gib, At: t0}, t0)
	if w, _ := m.weightFor(job("e2e")); w.CPU != 9 || w.Mem != 9*gib {
		t.Errorf("learned weight %+v", w)
	}
	if w, _ := m.weightFor(job("nohistory")); w != DefaultWeight {
		t.Errorf("default weight %+v", w)
	}
	if w, _ := m.weightFor(&config.Job{Name: "e2e", Weight: &config.Weight{CPU: 2, Mem: 1 * gib}}); w.CPU != 2 || w.Mem != 1*gib {
		t.Errorf("declared weight %+v", w)
	}
}

func TestFailureOnABusyHostIsLoadAffected(t *testing.T) {
	m := warm(t, newMon(t, func(context.Context) (sched.Sample, error) { return busyHost(), nil }, nil))
	a, _ := m.Enter(context.Background(), job("a"), false, nil)
	a.Done(JobEnd{OK: false})
	b, _ := m.Enter(context.Background(), job("b"), false, nil)
	b.Done(JobEnd{OK: true})
	byJob := map[string]string{}
	for _, l := range lines(t, m) {
		byJob[l.Job] = l.Outcome
	}
	if byJob["a"] != sched.OutcomeLoadAffected || byJob["b"] != sched.OutcomePass {
		t.Errorf("%v", byJob)
	}
	if !m.HostBusy() {
		t.Error("HostBusy false")
	}
	if got := m.Finish(RunEnd{OK: false, DeadlineHit: true, Passed: 1, Total: 2}); got != sched.OutcomeCancelledDead {
		t.Errorf("run outcome %s", got)
	}
	var run metrics.Line
	for _, l := range lines(t, m) {
		if l.Kind == metrics.KindRun {
			run = l
		}
	}
	if run.JobsPassed != 1 || run.JobsTotal != 2 || run.Outcome != sched.OutcomeCancelledDead {
		t.Errorf("%+v", run)
	}
}

func TestQuietFailureIsAGateFailure(t *testing.T) {
	m := warm(t, newMon(t, func(context.Context) (sched.Sample, error) { return idle(), nil }, nil))
	a, _ := m.Enter(context.Background(), job("a"), false, nil)
	a.Done(JobEnd{OK: false})
	if l := lines(t, m)[0]; l.Outcome != sched.OutcomeGate {
		t.Errorf("%s", l.Outcome)
	}
}

func TestOffModeDoesNothing(t *testing.T) {
	m := newMon(t, func(context.Context) (sched.Sample, error) { return idle(), nil }, nil)
	m.Mode = userconfig.Off
	s, err := m.Enter(context.Background(), job("a"), false, nil)
	if s != nil || err != nil {
		t.Fatal(s, err)
	}
	s.Done(JobEnd{OK: true}) // nil Slot
	if got := m.Finish(RunEnd{OK: true}); got != "" {
		t.Errorf("outcome %q", got)
	}
	if _, err := os.Stat(m.MetricsDir); err == nil {
		t.Error("wrote metrics while off")
	}
	var nilMon *Monitor
	if nilMon.Enabled() || nilMon.HostBusy() {
		t.Error("nil monitor")
	}
}

func TestSamplerFailureDoesNotFailTheRun(t *testing.T) {
	m := warm(t, newMon(t, func(context.Context) (sched.Sample, error) { return sched.Sample{}, os.ErrNotExist }, nil))
	s, err := m.Enter(context.Background(), job("a"), true, nil)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	s.Done(JobEnd{OK: true})
	l := lines(t, m)[0]
	if !strings.Contains(l.WouldDelay, "no capacity") {
		t.Errorf("want the missing capacity named: %q", l.WouldDelay)
	}
}

func TestNativeTakesAHostLease(t *testing.T) {
	m := newMon(t, nil, nil)
	s, _ := m.Enter(context.Background(), job("a"), true, nil)
	if ls := m.Store.Leases(); len(ls) != 1 || ls[0].Place != sched.OnHost {
		t.Errorf("%+v", ls)
	}
	s.Done(JobEnd{OK: true})
}

func TestEnterNeverSamplesItself(t *testing.T) {
	block := make(chan struct{})
	var first atomic.Bool
	first.Store(true)
	m := newMon(t, func(context.Context) (sched.Sample, error) {
		if first.CompareAndSwap(true, false) {
			<-block // the first reading is slow
		}
		return idle(), nil
	}, nil)
	m.Start()
	start := time.Now()
	s, _ := m.Enter(context.Background(), job("a"), false, nil)
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("Enter waited for a sample")
	}
	close(block)
	for i := 0; i < 200 && !s.isFilled(); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	s.Done(JobEnd{OK: true})
	if l := lines(t, m)[0]; l.HostCPU == 0 {
		t.Errorf("the first sample after Enter should fill the job's machine figures: %+v", l)
	}
}
