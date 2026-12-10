package worker

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/ui"
)

// recView is a core.View that records what a worker tells it.
type recView struct {
	mu       sync.Mutex
	started  int
	progress []string
}

func (v *recView) Started() { v.mu.Lock(); v.started++; v.mu.Unlock() }
func (v *recView) Progress(text string) {
	v.mu.Lock()
	v.progress = append(v.progress, text)
	v.mu.Unlock()
}

func (v *recView) lines() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.progress...)
}

func (v *recView) text() string { return strings.Join(v.lines(), "\n") }

// tick is a clock that moves only when told.
type tick struct{ t time.Time }

func (c *tick) now() time.Time { return c.t }

func newTick() *tick { return &tick{time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)} }

func threeJobs() *config.Config {
	job := func() *config.Job { return &config.Job{Steps: []config.Step{{Run: "true"}}} }
	live := &config.Job{Live: true, Steps: []config.Step{{Run: "true"}}}
	return &config.Config{Jobs: map[string]*config.Job{"a": job(), "b": job(), "c": live}, JobOrder: []string{"a", "b", "c"}}
}

// Jobs start, the run moves from preparing to running once, and each line says how far the run is and for how long.
func TestProgressCountsJobsAndElapsed(t *testing.T) {
	v, clk := &recView{}, newTick()
	p := newProgress(v, clk.now)
	p.planned(threeJobs())(false)
	p.Header("idem 0.5.0 · alpha @ abc1234 · linux/arm64")
	if v.started != 0 {
		t.Fatal("Started was called before a job began")
	}
	clk.t = clk.t.Add(4 * time.Second)
	p.Started("a")
	p.Started("b")
	clk.t = clk.t.Add(2*time.Minute + 10*time.Second)
	p.Done(ui.Job{Name: "a", OK: true, Duration: 12 * time.Second})
	p.Done(ui.Job{Name: "b", Duration: 3 * time.Second, Reason: "exit 1"})
	got := v.text()
	for _, want := range []string{
		"idem 0.5.0 · alpha @ abc1234 · linux/arm64",
		"running 0/3 · a started · 4s in",
		"running 0/3 · b started · 4s in",
		"running 1/3 · a passed in 12s · 2m14s in",
		"running 2/3 · b failed in 3s · 2m14s in",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if v.started != 1 {
		t.Errorf("Started was called %d times, want once", v.started)
	}
}

// A run that reuses a pass has only its live jobs to do.
func TestProgressTotalIsTheLiveJobsOfAReuse(t *testing.T) {
	v := &recView{}
	p := newProgress(v, newTick().now)
	p.planned(threeJobs())(true)
	p.Started("c")
	if got := v.text(); !strings.Contains(got, "running 0/1 · c started") {
		t.Errorf("got:\n%s", got)
	}
}

// A job that waits for the machine says so, once per reason: admission repeats its note every half minute.
func TestProgressSaysWhatAJobWaitsForOnce(t *testing.T) {
	v := &recView{}
	p := newProgress(v, newTick().now)
	p.planned(threeJobs())(false)
	for range 3 {
		p.Waiting("a", "heavy lane: behind alpha e2e @ 3f1c2ab")
	}
	p.Waiting("a", "memory: 14.0 GiB in use")
	p.Waiting("b", "memory: 14.0 GiB in use")
	var waits int
	for _, l := range v.lines() {
		if strings.Contains(l, "waiting") {
			waits++
		}
	}
	if waits != 3 {
		t.Errorf("%d waiting lines, want 3 (one per job and reason):\n%s", waits, v.text())
	}
	if v.started != 0 {
		t.Error("a job that only waits has not started the run")
	}
}

// The owner's uncommitted files are not the hub's business.
func TestProgressLeavesOutTheDirtyTreeNote(t *testing.T) {
	v := &recView{}
	p := newProgress(v, newTick().now)
	p.Note("testing commit abc1234; 3 uncommitted file(s) are not included")
	p.Note("ignoring the idem user config: bad key")
	if got := v.text(); strings.Contains(got, "uncommitted") || !strings.Contains(got, "ignoring the idem user config") {
		t.Errorf("got:\n%s", got)
	}
}

// Skipped and stopped jobs count as decided, so the count reaches the total.
func TestProgressCountsSkippedAndStoppedJobs(t *testing.T) {
	v := &recView{}
	p := newProgress(v, newTick().now)
	p.planned(threeJobs())(false)
	p.Done(ui.Job{Name: "a", Skipped: true})
	p.Done(ui.Job{Name: "b", Stopped: true, Reason: "run stopped"})
	p.Done(ui.Job{Name: "c", OK: true})
	got := v.text()
	for _, want := range []string{"a skipped", "b stopped", "running 3/3 · c passed"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
