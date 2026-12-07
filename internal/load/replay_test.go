package load

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

// The replay test (design §4.8.9, §10): a metrics line holds enough to judge its job again. testdata/replay.jsonl
// has one synthetic line per shape that idem has written since 0.2. replayExpect is keyed by line index (from 0) and
// says what 0.4 makes of each line: a job line's verdict, or a run line's verdict folded from its job lines.
var replayExpect = map[int]struct {
	shape string
	want  sched.Verdict
}{
	0:  {"0.2: never started, cancelled at the run deadline (0 ms, no samples, gate)", sched.VerdictNotTested},
	1:  {"0.2: pass", sched.VerdictPass},
	2:  {"0.2 run: cancelled at the deadline, 1 of 2 passed", sched.VerdictNotTested},
	3:  {"0.3.0: pass", sched.VerdictPass},
	4:  {"0.3.0: never started, cancelled at the run deadline (notStarted, gate)", sched.VerdictNotTested},
	5:  {"0.3.0 run: cancelled at the deadline, 1 not started", sched.VerdictNotTested},
	6:  {"0.3.0: 0 ms, no samples, gate: Docker refused --cpus", sched.VerdictNotTested},
	7:  {"0.3.0 run: gate, its one job never ran", sched.VerdictNotTested},
	8:  {"0.3.1: timed out under a reduced grant (load-affected)", sched.VerdictNotTested},
	9:  {"0.3.1 run: load-affected by a timeout", sched.VerdictNotTested},
	10: {"0.3.1: timed out at the deadline under a reduced grant (load-affected)", sched.VerdictNotTested},
	11: {"0.3.1 run: load-affected by a timeout", sched.VerdictNotTested},
	12: {"0.3.1: timed out under a reduced grant (load-affected)", sched.VerdictNotTested},
	13: {"0.3.1 run: load-affected by a timeout", sched.VerdictNotTested},
	14: {"0.3.1: its own exit under a reduced grant (load-affected)", sched.VerdictFailure},
	15: {"0.3.1 run: load-affected by its own exit", sched.VerdictFailure},
	16: {"0.3.2: stop run-deadline", sched.VerdictNotTested},
	17: {"0.3.2: pass", sched.VerdictPass},
	18: {"0.3.2 run: not tested at the run deadline", sched.VerdictNotTested},
	19: {"0.4: light pass, exit 0", sched.VerdictPass},
	20: {"0.4: heavy pass after a wait for the heavy lane", sched.VerdictPass},
	21: {"0.4 run: pass", sched.VerdictPass},
	22: {"0.4: its own exit 1", sched.VerdictFailure},
	23: {"0.4 run: gate", sched.VerdictFailure},
	24: {"0.4: hung, network off", sched.VerdictFailure},
	25: {"0.4 run: gate by a hang", sched.VerdictFailure},
	26: {"0.4: hung, network on (stop no-progress)", sched.VerdictNotTested},
	27: {"0.4 run: not tested, no progress", sched.VerdictNotTested},
	28: {"0.4: busy and silent, stopped at its timeout", sched.VerdictNotTested},
	29: {"0.4 run: not tested at a timeout", sched.VerdictNotTested},
	30: {"0.4: killed for memory (observe, no retry)", sched.VerdictResource},
	31: {"0.4: pass beside it", sched.VerdictPass},
	32: {"0.4 run: resource", sched.VerdictResource},
}

func TestReplayFixture(t *testing.T) {
	lines := readReplay(t, "testdata/replay.jsonl", true)
	checkExpectCoversFixture(t, lines)
	var legacy, current int
	for i, l := range lines {
		if l.Kind != metrics.KindJob {
			continue
		}
		e := replayExpect[i]
		if got := sched.Judge(replayFacts(l)); got != e.want {
			t.Errorf("line %d (%s): %s, want %s", i, e.shape, got, e.want)
		}
		if !atLeast04(l.Idem) {
			legacy++
			continue
		}
		current++
		rec, ok := recordedVerdict(l.Outcome)
		if !ok {
			t.Errorf("line %d (%s): outcome %q has no verdict", i, e.shape, l.Outcome)
		} else if got := sched.Judge(FactsFromLine(l)); got != rec {
			t.Errorf("line %d (%s): recorded %s (%s), judged %s", i, e.shape, rec, l.Outcome, got)
		}
	}
	if legacy == 0 || current == 0 {
		t.Fatalf("the fixture needs lines from before and after 0.4: %d, %d", legacy, current)
	}
}

// A run's verdict is the fold of its jobs' verdicts. For a 0.4 run the outcome it recorded must be that fold too. An
// older run's outcome came from older rules; the table says what 0.4 makes of it.
func TestReplayRunLines(t *testing.T) {
	lines := readReplay(t, "testdata/replay.jsonl", true)
	checkExpectCoversFixture(t, lines)
	runs := 0
	for i, l := range lines {
		if l.Kind != metrics.KindRun {
			continue
		}
		runs++
		e := replayExpect[i]
		got := foldRun(l, jobLinesOf(lines, l))
		if got != e.want {
			t.Errorf("line %d (%s): fold %s, want %s", i, e.shape, got, e.want)
		}
		if atLeast04(l.Idem) {
			if rec, ok := recordedVerdict(l.Outcome); !ok || rec != got {
				t.Errorf("line %d (%s): recorded %q, fold %s", i, e.shape, l.Outcome, got)
			}
		}
	}
	if runs == 0 {
		t.Fatal("no run lines")
	}
}

// TestReplayRealLog replays a real metrics file: IDEM_REPLAY_LOG=~/.local/state/idem/metrics/2026-12.jsonl. It
// checks P1 and P2 on every job line and prints what 0.4 makes of each recorded outcome. Never commit a real log.
func TestReplayRealLog(t *testing.T) {
	path := os.Getenv("IDEM_REPLAY_LOG")
	if path == "" {
		t.Skip("set IDEM_REPLAY_LOG to a metrics file to replay it")
	}
	lines := readReplay(t, path, false)
	table := map[string]map[sched.Verdict]int{}
	jobs := 0
	for i, l := range lines {
		if l.Kind != metrics.KindJob {
			continue
		}
		jobs++
		f := replayFacts(l)
		v := sched.Judge(f)
		if err := verdictProperties(f, v); err != nil {
			t.Errorf("line %d (%s %s, idem %s): %v", i, l.Repo, l.Job, l.Idem, err)
		}
		if atLeast04(l.Idem) {
			if rec, ok := recordedVerdict(l.Outcome); ok && rec != v {
				t.Errorf("line %d (%s %s, idem %s): recorded %s (%s), judged %s", i, l.Repo, l.Job, l.Idem, rec, l.Outcome, v)
			}
		}
		if table[l.Outcome] == nil {
			table[l.Outcome] = map[sched.Verdict]int{}
		}
		table[l.Outcome][v]++
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d job lines of %d\nrecorded outcome -> 0.4 verdict: count\n", jobs, len(lines))
	outs := make([]string, 0, len(table))
	for o := range table {
		outs = append(outs, o)
	}
	slices.Sort(outs)
	for _, o := range outs {
		for _, v := range []sched.Verdict{sched.VerdictPass, sched.VerdictFailure, sched.VerdictResource, sched.VerdictNotTested} {
			if n := table[o][v]; n > 0 {
				fmt.Fprintf(&b, "  %-18s -> %-10s %d\n", o, v, n)
			}
		}
	}
	t.Log(b.String())
}

// verdictProperties is P1 and P2 (internal/sched TestJudgeP1, TestJudgeP2) for one line.
func verdictProperties(f sched.JobFacts, v sched.Verdict) error {
	switch v {
	case sched.VerdictFailure:
		own := f.Exit != nil && *f.Exit != 0 && f.Started && !f.StartFailed && f.Stop == "" && !f.Cancelled && !f.OOM
		hung := f.Hung && !f.Net && f.Started && !f.Cancelled && !f.OOM
		off := f.Mode == "off" && (f.Stop == "timeout" || f.Stop == "run-deadline")
		if !own && !hung && !off {
			return fmt.Errorf("P1: a failure without cause: %+v", f)
		}
	case sched.VerdictPass:
		if !f.Started || f.Exit == nil || *f.Exit != 0 || f.Stop != "" || f.Hung || f.StartFailed || f.Cancelled || f.OOM || f.IdemError {
			return fmt.Errorf("P2: a pass without cause: %+v", f)
		}
	}
	return nil
}

// replayFacts reads a line by its idem's version: a 0.4 line records its facts, an older one is read by legacyFacts.
func replayFacts(l metrics.Line) sched.JobFacts {
	if atLeast04(l.Idem) {
		return FactsFromLine(l)
	}
	return legacyFacts(l)
}

// legacyFacts reads a line written before 0.4, which records no exit code and no hang: a not-started mark means the
// job never started; timedOut or a stop is a stop; 0 ms with no CPU and no pass means Docker could not start the
// container; a pass is exit 0; a gate or load-affected outcome with no stop is the job's own non-zero exit; a
// resource outcome is a memory kill.
func legacyFacts(l metrics.Line) sched.JobFacts {
	f := sched.JobFacts{Mode: l.Mode, Started: !l.NotStarted, Cancelled: l.Cancelled, Stop: l.Stop}
	if f.Stop == "" && l.TimedOut {
		f.Stop = "timeout" // before 0.3.2 the line did not say which clock; both are not tested
	}
	if l.DurMs == 0 && l.PeakCPU == 0 && l.Outcome != sched.OutcomePass {
		f.StartFailed = true
	}
	switch {
	case l.Outcome == sched.OutcomePass:
		f.Exit = intp(0)
	case (l.Outcome == sched.OutcomeGate || l.Outcome == sched.OutcomeLoadAffected) && f.Stop == "":
		f.Exit = intp(1)
	case l.Outcome == sched.OutcomeResource:
		f.OOM = true
	}
	return f
}

func intp(n int) *int { return &n }

// recordedVerdict is the verdict an outcome class names. false for a class that names none.
func recordedVerdict(outcome string) (sched.Verdict, bool) {
	switch outcome {
	case sched.OutcomePass:
		return sched.VerdictPass, true
	case sched.OutcomeGate, sched.OutcomeLoadAffected, sched.OutcomeCancelledDead:
		return sched.VerdictFailure, true
	case sched.OutcomeResource:
		return sched.VerdictResource, true
	case sched.OutcomeNotTested, sched.OutcomeBusy:
		return sched.VerdictNotTested, true
	}
	return "", false
}

// foldRun is a run's verdict from its jobs' lines, the last attempt of each job counting: any failure makes a failed
// run; else a memory kill makes a resource run; else a job not tested or not started makes it not tested; else it
// passed. A run with a job that has no line, or no job at all, is not tested: it is never a pass (design §4.8.5).
func foldRun(run metrics.Line, jobs []metrics.Line) sched.Verdict {
	last := map[string]metrics.Line{}
	for _, j := range jobs {
		if prev, ok := last[j.Job]; !ok || j.Attempt >= prev.Attempt {
			last[j.Job] = j
		}
	}
	seen := map[sched.Verdict]bool{}
	for _, j := range last {
		seen[sched.Judge(replayFacts(j))] = true
	}
	switch {
	case seen[sched.VerdictFailure]:
		return sched.VerdictFailure
	case seen[sched.VerdictResource]:
		return sched.VerdictResource
	case seen[sched.VerdictNotTested], len(last) == 0, run.JobsNotStarted > 0, run.JobsTotal > len(last):
		return sched.VerdictNotTested
	}
	return sched.VerdictPass
}

func jobLinesOf(lines []metrics.Line, run metrics.Line) []metrics.Line {
	var out []metrics.Line
	for _, l := range lines {
		if l.Kind == metrics.KindJob && l.Repo == run.Repo && l.Run == run.Run {
			out = append(out, l)
		}
	}
	return out
}

// atLeast04 reports whether a line was written by idem 0.4 or later. A development build ("0.0.0-dev") reads as
// older.
func atLeast04(idem string) bool {
	parts := strings.SplitN(strings.TrimPrefix(idem, "v"), ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && (major > 0 || minor >= 4)
}

// readReplay reads a metrics file. strict (the fixture) fails on a bad line or an unknown key, so a misspelled key in
// the fixture cannot pass unread; a real log skips what it cannot read, as metrics.Read does.
func readReplay(t *testing.T, path string, strict bool) []metrics.Line {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var out []metrics.Line
	for n := 0; sc.Scan(); n++ {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var l metrics.Line
		dec := json.NewDecoder(bytes.NewReader(raw))
		if strict {
			dec.DisallowUnknownFields()
		}
		if err := dec.Decode(&l); err != nil {
			if strict {
				t.Fatalf("%s line %d: %v", path, n, err)
			}
			continue
		}
		out = append(out, l)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func checkExpectCoversFixture(t *testing.T, lines []metrics.Line) {
	t.Helper()
	if len(replayExpect) != len(lines) {
		t.Fatalf("the expect table has %d entries for %d lines", len(replayExpect), len(lines))
	}
	for i := range lines {
		if _, ok := replayExpect[i]; !ok {
			t.Fatalf("line %d has no expectation", i)
		}
	}
}
