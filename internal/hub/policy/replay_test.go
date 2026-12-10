package policy

import (
	"bufio"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/metrics"
)

func fixture(t *testing.T) []Arrival {
	t.Helper()
	lines, err := metrics.Read("testdata/replay", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return ArrivalsFromLog(lines)
}

func byRun(rs []Result) map[string]Result {
	m := map[string]Result{}
	for _, r := range rs {
		m[r.Run] = r
	}
	return m
}

func TestArrivalsFromTheMetricsLog(t *testing.T) {
	as := fixture(t)
	if len(as) != 5 {
		t.Fatalf("%d arrivals, want 5", len(as))
	}
	a1 := as[0]
	if a1.Run != "a1" || !a1.At.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("first arrival %+v", a1)
	}
	if a1.Light != 2*time.Minute || len(a1.Heavy) != 1 || a1.Heavy[0] != 10*time.Minute {
		t.Errorf("a1 jobs: light %v heavy %v", a1.Light, a1.Heavy)
	}
	if a1.Recorded != 10*time.Minute || a1.Outcome != "pass" {
		t.Errorf("a1 recorded %v %s", a1.Recorded, a1.Outcome)
	}
	if !as[4].NotTested() || as[0].NotTested() {
		t.Error("b2 ended out of push time, a1 passed")
	}
}

// The slice 1 order (one FIFO): the repo that sent four runs first holds the slot for 40 minutes.
func TestReplayFIFO(t *testing.T) {
	got := byRun(Simulate(fixture(t), Settings{}, 1))
	for run, want := range map[string]time.Duration{
		"a1": 10 * time.Minute, "a2": 19*time.Minute + 50*time.Second, "a3": 29*time.Minute + 40*time.Second,
		"b1": 39*time.Minute + 30*time.Second, "b2": 47*time.Minute + 20*time.Second,
	} {
		if got[run].ToVerdict() != want {
			t.Errorf("fifo %s: %v, want %v", run, got[run].ToVerdict(), want)
		}
	}
}

// The fair order: after alpha's first turn, beta gets the next one, then they alternate.
func TestReplayFair(t *testing.T) {
	got := byRun(Simulate(fixture(t), Settings{Fair: true}, 1))
	for run, want := range map[string]time.Duration{
		"a1": 10 * time.Minute, "b1": 19*time.Minute + 30*time.Second, "a2": 29*time.Minute + 50*time.Second,
		"b2": 37*time.Minute + 20*time.Second, "a3": 47*time.Minute + 40*time.Second,
	} {
		if got[run].ToVerdict() != want {
			t.Errorf("fair %s: %v, want %v", run, got[run].ToVerdict(), want)
		}
	}
}

func TestReplaySummaryPerRepo(t *testing.T) {
	fifo := Summarize(Simulate(fixture(t), Settings{}, 1))
	fair := Summarize(Simulate(fixture(t), Settings{Fair: true}, 1))
	if len(fifo) != 2 || fifo[0].Repo != "alpha" || fifo[1].Repo != "beta" {
		t.Fatalf("summary %+v", fifo)
	}
	if fifo[1].NotTested != 1 || fifo[0].NotTested != 0 || fifo[1].Runs != 2 {
		t.Errorf("beta: %+v", fifo[1])
	}
	if fair[1].P50 >= fifo[1].P50 {
		t.Errorf("beta p50 fair %v is not better than fifo %v", fair[1].P50, fifo[1].P50)
	}
	if fair[0].P90 <= fifo[0].P90 {
		t.Errorf("alpha p90 fair %v: it should pay for beta's share (fifo %v)", fair[0].P90, fifo[0].P90)
	}
	if txt := ReplayText(fifo, fair); txt == "" {
		t.Error("no text")
	}
}

func TestReplayWithTwoSlots(t *testing.T) {
	a := []Arrival{
		{Repo: "alpha", Run: "x", At: t0, Heavy: []time.Duration{10 * time.Minute}},
		{Repo: "alpha", Run: "y", At: t0, Heavy: []time.Duration{10 * time.Minute}},
	}
	one := byRun(Simulate(a, Settings{Fair: true}, 1))
	two := byRun(Simulate(a, Settings{Fair: true}, 2))
	if one["y"].ToVerdict() != 20*time.Minute || two["y"].ToVerdict() != 10*time.Minute {
		t.Errorf("one slot %v, two slots %v", one["y"].ToVerdict(), two["y"].ToVerdict())
	}
}

// A run with several heavy jobs asks for the lane again after each; the run of another repo gets its turn in between.
func TestReplayRunWithTwoHeavyJobs(t *testing.T) {
	a := []Arrival{
		{Repo: "alpha", Run: "two", At: t0, Heavy: []time.Duration{5 * time.Minute, 5 * time.Minute}},
		{Repo: "beta", Run: "one", At: t0.Add(time.Second), Heavy: []time.Duration{5 * time.Minute}},
	}
	fair := byRun(Simulate(a, Settings{Fair: true}, 1))
	if fair["one"].ToVerdict() != 10*time.Minute-time.Second {
		t.Errorf("beta waited for one job of alpha, not two: %v", fair["one"].ToVerdict())
	}
	if fair["two"].ToVerdict() != 15*time.Minute {
		t.Errorf("alpha: %v", fair["two"].ToVerdict())
	}
	fifo := byRun(Simulate(a, Settings{}, 1))
	if fifo["one"].ToVerdict() != 15*time.Minute-time.Second || fifo["two"].ToVerdict() != 10*time.Minute {
		t.Errorf("fifo: beta %v, alpha %v; the older run keeps the lane for its second job", fifo["one"].ToVerdict(), fifo["two"].ToVerdict())
	}
}

func TestReplayRunsWithNoHeavyJobNeverWait(t *testing.T) {
	a := []Arrival{
		{Repo: "alpha", Run: "e2e", At: t0, Heavy: []time.Duration{time.Hour}},
		{Repo: "beta", Run: "unit", At: t0.Add(time.Minute), Light: 3 * time.Minute},
	}
	if got := byRun(Simulate(a, Settings{Fair: true}, 1))["unit"].ToVerdict(); got != 3*time.Minute {
		t.Errorf("a light run waited: %v", got)
	}
}

// TestReplayRealLog runs a real metrics file through both orders and prints the table: IDEM_REPLAY_LOG=<path to a
// monthly file such as 2026-12.jsonl>. Never commit a real log.
func TestReplayRealLog(t *testing.T) {
	path := os.Getenv("IDEM_REPLAY_LOG")
	if path == "" {
		t.Skip("set IDEM_REPLAY_LOG to a metrics file to replay it")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines []metrics.Line
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var l metrics.Line
		if json.Unmarshal(sc.Bytes(), &l) == nil && l.V >= 1 {
			lines = append(lines, l)
		}
	}
	as := ArrivalsFromLog(lines)
	t.Logf("%d runs from %d lines\n%s", len(as), len(lines),
		ReplayText(Summarize(Simulate(as, Settings{}, 1)), Summarize(Simulate(as, Settings{Fair: true}, 1))))
}
