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
	a.Done(JobEnd{Exit: intp(1)}) // its own failure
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
	a.Done(JobEnd{Exit: intp(1)}) // its own failure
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
	// Its metrics line says it was native, so the report leaves it out of the grant comparison (design §4.8.9).
	c, _ := m.Enter(context.Background(), job("b"), false, nil)
	c.Done(JobEnd{OK: true})
	ls := lines(t, m)
	if len(ls) != 2 || ls[0].Job != "a" || !ls[0].Native || ls[1].Native {
		t.Errorf("native marks: %+v", ls)
	}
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

// limited makes the slot look like an enforced container job with a CPU limit.
func limited(s *Slot, grant float64) {
	s.grant = sched.Pool{CPU: grant, Mem: gib}
	s.adm.Limited, s.entry.GrantCPU = true, grant
}

func TestSlotRecordsCPUStats(t *testing.T) {
	m := newMon(t, nil, nil)
	s, _ := m.Enter(context.Background(), job("a"), false, nil)
	limited(s, 3) // threshold 2.7
	for _, c := range []float64{1, 2, 3, 4} {
		s.measured(sched.Pool{CPU: c, Mem: gib})
	}
	s.Done(JobEnd{OK: true})
	l := lines(t, m)[0]
	if l.CPUMean != 2.5 || l.CPUP90 != 4 || l.CPUOverShare != 0.5 {
		t.Errorf("mean %v p90 %v over %v, want 2.5 4 0.5", l.CPUMean, l.CPUP90, l.CPUOverShare)
	}
}

func TestSampleAtNinetyPercentIsNotOver(t *testing.T) {
	m := newMon(t, nil, nil)
	s, _ := m.Enter(context.Background(), job("a"), false, nil)
	limited(s, 2) // threshold 1.8
	for _, c := range []float64{1, 1.8, 1.9, 2.5} {
		s.measured(sched.Pool{CPU: c})
	}
	s.Done(JobEnd{OK: true})
	if l := lines(t, m)[0]; l.CPUOverShare != 0.5 {
		t.Errorf("over share %v, want 0.5 (1.8 is not over)", l.CPUOverShare)
	}
}

func TestUncappedRunHasNoOverShare(t *testing.T) {
	m := newMon(t, nil, nil)
	s, _ := m.Enter(context.Background(), job("a"), false, nil)
	s.measured(sched.Pool{CPU: 5})
	s.Done(JobEnd{OK: true})
	if l := lines(t, m)[0]; l.CPUOverShare != 0 || l.CPUP90 != 5 || l.GrantCPU != 0 {
		t.Errorf("line %+v", l)
	}
}

func TestLearnedAskComesDownAfterThrottledRuns(t *testing.T) {
	m := newMon(t, nil, nil)
	at := func(i int) time.Time { return t0.Add(-time.Duration(100-i) * time.Minute) }
	for i := 0; i < 5; i++ { // old idem lines: peak 9.0, no p90, no grant
		_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", PeakCPU: 9, PeakMem: gib, At: at(i)}, t0)
	}
	for i := 5; i < 15; i++ { // throttled, not mostly, at grant 7
		_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", PeakCPU: 7.2, PeakMem: gib,
			GrantCPU: 7, CPUP90: 6.5, CPUOverShare: 0.3, HostCapCPU: 12, VMCapCPU: 12, At: at(i)}, t0)
	}
	if w, _ := m.weightFor(job("e2e")); w.CPU != 7 {
		t.Errorf("learned cpu ask %v, want 7", w.CPU)
	}
}

func TestOldLineCountsAsUncappedPeak(t *testing.T) {
	m := newMon(t, nil, nil)
	_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", PeakCPU: 9, PeakMem: gib, At: t0}, t0)
	if w, _ := m.weightFor(job("e2e")); w.CPU != 9 {
		t.Errorf("learned cpu ask %v, want 9", w.CPU)
	}
}

// A cancelled run was cut short and a not-started line never ran: neither feeds the learned ask, as the report
// leaves them out of its figures.
func TestLearnedAskLeavesOutCancelledAndNotStartedLines(t *testing.T) {
	m := newMon(t, nil, nil)
	for i := 0; i < 5; i++ {
		_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", PeakCPU: 3, PeakMem: gib,
			At: t0.Add(-time.Duration(i+1) * time.Minute)}, t0)
	}
	_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", PeakCPU: 9, PeakMem: 8 * gib, Cancelled: true, At: t0}, t0)
	_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", PeakCPU: 9, PeakMem: 8 * gib, NotStarted: true, At: t0}, t0)
	w, _ := m.weightFor(job("e2e"))
	if w.CPU != 3 || w.Mem > 2*gib {
		t.Errorf("learned ask %+v, want 3 cores and the 1 GiB of the finished runs", w)
	}
}

// A line with a p90 of 0 but some CPU (a mean) is a new line, not an old one: its peak is not its p90.
func TestNewLineWithZeroP90IsNotReadAsOld(t *testing.T) {
	m := newMon(t, nil, nil)
	_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", PeakCPU: 6, CPUMean: 0.05, PeakMem: gib, At: t0}, t0)
	if w, _ := m.weightFor(job("e2e")); w.CPU >= 6 {
		t.Errorf("learned cpu ask %v: the one burst sample (peak 6) became the p90", w.CPU)
	}
}

func TestMostlyThrottledAskIsHeldAtThePoolCeiling(t *testing.T) {
	m := newMon(t, nil, nil)
	_ = metrics.Append(m.MetricsDir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", PeakCPU: 8, PeakMem: gib,
		GrantCPU: 9, CPUP90: 8.9, CPUOverShare: 0.8, HostCapCPU: 12, VMCapCPU: 6, At: t0}, t0) // pool 6 x 0.85 = 5.1
	if w, _ := m.weightFor(job("e2e")); w.CPU < 5.09 || w.CPU > 5.11 {
		t.Errorf("learned cpu ask %v, want 5.1", w.CPU)
	}
}

// Design §4.8.4: a job's lane is its `heavy:`; else heavy when the median CPU work of its last 10 passed container runs
// is at least 600 core-seconds. A run that failed, or that a clock, a signal or a hang stopped, did only part of its
// work and is left out, as are native runs and other repos' runs. A line without workCpu uses mean × duration, and is
// left out with no mean. No passed run is light.
func TestLaneFromHistory(t *testing.T) {
	m := newMon(t, nil, nil)
	at := func(i int) time.Time { return t0.Add(-time.Duration(100-i) * time.Minute) }
	add := func(job string, n int, l metrics.Line) {
		for i := range n {
			l.Kind, l.Job, l.At = metrics.KindJob, job, at(i)
			if l.Repo == "" {
				l.Repo = "gamma"
			}
			if l.Outcome == "" {
				l.Outcome = sched.OutcomePass
			}
			_ = metrics.Append(m.MetricsDir, l, t0)
		}
	}
	add("e2e", 10, metrics.Line{WorkCPU: 700})
	add("mixed", 6, metrics.Line{WorkCPU: 700})
	add("mixed", 4, metrics.Line{WorkCPU: 100})
	add("even", 5, metrics.Line{WorkCPU: 700})
	add("even", 5, metrics.Line{WorkCPU: 100})
	add("old", 1, metrics.Line{CPUMean: 10, DurMs: 80000}) // a 0.3.1 line: 10 cores for 80 s is 800 core-seconds
	add("nomean", 10, metrics.Line{PeakCPU: 9, DurMs: 80000})
	// Each of these is 10 heavy-looking lines that are no passed container run of the job: any one counted is heavy.
	left := map[string]metrics.Line{
		"failed":      {WorkCPU: 5000, Outcome: sched.OutcomeGate, Exit: intp(1)},
		"loadhit":     {WorkCPU: 5000, Outcome: sched.OutcomeLoadAffected},
		"timeout":     {WorkCPU: 5000, Outcome: sched.OutcomePass, Stop: "timeout"},
		"noprogress":  {WorkCPU: 5000, Outcome: sched.OutcomePass, Stop: "no-progress"},
		"hung":        {WorkCPU: 5000, Outcome: sched.OutcomePass, Hung: true},
		"notstarted":  {WorkCPU: 5000, Outcome: sched.OutcomePass, NotStarted: true},
		"cancelled":   {WorkCPU: 5000, Outcome: sched.OutcomePass, Cancelled: true},
		"timedout":    {WorkCPU: 5000, Outcome: sched.OutcomePass, TimedOut: true},
		"native":      {WorkCPU: 5000, Native: true},
		"otherrepo":   {WorkCPU: 5000, Repo: "beta"},
		"resource":    {WorkCPU: 5000, Outcome: sched.OutcomeResource, OOM: true},
		"notTestedOK": {WorkCPU: 5000, Outcome: sched.OutcomeNotTested},
	}
	for job, l := range left {
		add(job, 10, l)
	}
	for _, tc := range []struct {
		job  *config.Job
		want sched.Lane
	}{
		{job("e2e"), sched.Heavy},
		{job("mixed"), sched.Heavy},
		{job("even"), sched.Light},
		{job("old"), sched.Heavy},
		{job("nomean"), sched.Light},
		{job("fresh"), sched.Light},
		{&config.Job{Name: "e2e", Heavy: &no}, sched.Light},
		{&config.Job{Name: "fresh", Heavy: &yes}, sched.Heavy},
	} {
		if got := m.laneFor(tc.job); got != tc.want {
			t.Errorf("%s (heavy: %v): lane %s, want %s", tc.job.Name, tc.job.Heavy, got, tc.want)
		}
	}
	for name := range left {
		if got := m.laneFor(job(name)); got != sched.Light {
			t.Errorf("%s lines were counted: lane %s", name, got)
		}
	}
}

// A native job has no container: the container samples polling takes for it read 0, which is no measure of the CPU
// its processes used. Its usage has no samples, so a clock stop says "CPU use unknown", and its line no work.
func TestNativeJobHasNoCPUSamples(t *testing.T) {
	for _, native := range []bool{true, false} {
		m := newMon(t, nil, nil)
		now := t0
		m.Now = func() time.Time { return now }
		s, _ := m.Enter(context.Background(), job("a"), native, nil)
		for range 3 {
			s.measured(sched.Pool{CPU: 2})
		}
		now = now.Add(10 * time.Second)
		s.Done(JobEnd{TimedOut: true, Stop: "timeout"})
		u, l := m.Usage("a"), lines(t, m)[0]
		if native && (u.Samples != 0 || u.Work != 0 || l.WorkCPU != 0 || l.CPUMean != 0) {
			t.Errorf("native: usage %+v, line work %v mean %v: want no samples", u, l.WorkCPU, l.CPUMean)
		}
		if !native && (u.Samples != 3 || u.Work != 20 || l.WorkCPU != 20) {
			t.Errorf("container: usage %+v, line work %v: want 3 samples, 20 core-seconds", u, l.WorkCPU)
		}
	}
}
