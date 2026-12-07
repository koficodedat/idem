package load

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

// The replay test (design §4.8.9, §10): a metrics line holds enough to judge its job again. testdata/replay.jsonl
// has synthetic lines of every shape idem has written since 0.1.2. replayExpect says what 0.4 makes of each line: a
// job line's verdict, or a run line's verdict folded from its job lines. A job line is keyed run/job (run/job#1 for
// the retry after a memory kill), a run line run/.
var replayExpect = map[string]struct {
	shape string
	want  sched.Verdict
}{
	"a0/unit": {"0.1.2: its own failure, in a run the deadline did not stop", sched.VerdictFailure},
	"a0/":     {"0.1.2 run: gate", sched.VerdictFailure},

	"b1/e2e":   {"0.2: never started, cancelled at the run deadline (0 ms, no samples, gate)", sched.VerdictNotTested},
	"b1/unit":  {"0.2: pass", sched.VerdictPass},
	"b1/build": {"0.2: working when the run deadline fell (load-affected)", sched.VerdictNotTested},
	"b1/":      {"0.2 run: cancelled at the deadline, 1 of 3 passed", sched.VerdictNotTested},

	"a1/unit": {"0.3.0: pass", sched.VerdictPass},
	"a1/e2e":  {"0.3.0: never started, cancelled at the run deadline (notStarted, gate)", sched.VerdictNotTested},
	"a1/":     {"0.3.0 run: cancelled at the deadline, 1 not started", sched.VerdictNotTested},
	"g1/e2e":  {"0.3.0: 64 ms, no samples, unrounded grant, gate: Docker refused --cpus", sched.VerdictNotTested},
	"g1/":     {"0.3.0 run: gate, its one job never ran", sched.VerdictNotTested},

	"a2/e2e": {"0.3.1: timed out under a reduced grant (load-affected)", sched.VerdictNotTested},
	"a2/":    {"0.3.1 run: load-affected by a timeout", sched.VerdictNotTested},
	"b2/e2e": {"0.3.1: timed out at the deadline under a reduced grant (load-affected)", sched.VerdictNotTested},
	"b2/":    {"0.3.1 run: load-affected by a timeout", sched.VerdictNotTested},
	"g2/e2e": {"0.3.1: timed out under a reduced grant (load-affected)", sched.VerdictNotTested},
	"g2/":    {"0.3.1 run: load-affected by a timeout", sched.VerdictNotTested},
	"a3/e2e": {"0.3.1: its own exit under a reduced grant (load-affected)", sched.VerdictFailure},
	"a3/":    {"0.3.1 run: load-affected by its own exit", sched.VerdictFailure},

	"b3/e2e":  {"0.3.2: stop run-deadline", sched.VerdictNotTested},
	"b3/unit": {"0.3.2: pass", sched.VerdictPass},
	"b3/":     {"0.3.2 run: not tested at the run deadline", sched.VerdictNotTested},

	"a8/unit":  {"dev build of 0.4 (lane, exit 1) in a cancelled-deadline run: read as 0.4", sched.VerdictFailure},
	"a8/lint":  {"dev build of 0.4 with an exit and no lane: read as 0.4", sched.VerdictFailure},
	"a8/build": {"dev build of 0.4 with a lane and no exit: hung, network off", sched.VerdictFailure},
	"a8/e2e":   {"dev build of 0.4: stop run-deadline", sched.VerdictNotTested},
	"a8/":      {"dev build run: cancelled-deadline beside a failure", sched.VerdictFailure},

	"a4/unit":  {"0.4: light pass, exit 0", sched.VerdictPass},
	"a4/e2e":   {"0.4: heavy pass after a wait for the heavy lane", sched.VerdictPass},
	"a4/":      {"0.4 run: pass", sched.VerdictPass},
	"b4/unit":  {"0.4: its own exit 1", sched.VerdictFailure},
	"b4/":      {"0.4 run: gate", sched.VerdictFailure},
	"g4/e2e":   {"0.4: hung, network off", sched.VerdictFailure},
	"g4/":      {"0.4 run: gate by a hang", sched.VerdictFailure},
	"a5/audit": {"0.4: hung, network on (stop no-progress)", sched.VerdictNotTested},
	"a5/":      {"0.4 run: not tested, no progress", sched.VerdictNotTested},
	"b5/e2e":   {"0.4: busy and silent, stopped at its timeout", sched.VerdictNotTested},
	"b5/":      {"0.4 run: not tested at a timeout", sched.VerdictNotTested},
	"g5/e2e":   {"0.4: killed for memory (observe, no retry)", sched.VerdictResource},
	"g5/unit":  {"0.4: pass beside it", sched.VerdictPass},
	"g5/":      {"0.4 run: resource", sched.VerdictResource},

	"a6/unit":  {"0.4: its own exit 1", sched.VerdictFailure},
	"a6/e2e":   {"0.4: cancelled after unit failed, exit 1", sched.VerdictNotTested},
	"a6/":      {"0.4 run: gate by unit", sched.VerdictFailure},
	"b6/unit":  {"0.4: exit 0, then idem failed", sched.VerdictNotTested},
	"b6/":      {"0.4 run: not tested", sched.VerdictNotTested},
	"g6/e2e":   {"0.4: Docker could not start its first container (couldNotStart, notStarted)", sched.VerdictNotTested},
	"g6/lint":  {"0.4: step 1 exit 0, Docker could not start step 2 (couldNotStart only)", sched.VerdictNotTested},
	"g6/":      {"0.4 run: not tested, could not start", sched.VerdictNotTested},
	"a7/audit": {"0.4: hung, network on, no stop recorded", sched.VerdictNotTested},
	"a7/":      {"0.4 run: not tested", sched.VerdictNotTested},

	"b7/e2e":   {"0.4 enforce: killed for memory, attempt 0", sched.VerdictResource},
	"b7/e2e#1": {"0.4 enforce: the retry passed", sched.VerdictPass},
	"b7/":      {"0.4 run: the retry decides, pass", sched.VerdictPass},
	"g7/e2e":   {"0.4 enforce: killed for memory, attempt 0", sched.VerdictResource},
	"g7/e2e#1": {"0.4 enforce: Docker could not start the retry", sched.VerdictNotTested},
	"g7/":      {"0.4 run: the retry decides, not tested (design §7.1)", sched.VerdictNotTested},
}

func TestReplayFixture(t *testing.T) {
	r := newReplayLog(readReplay(t, "testdata/replay.jsonl", true))
	checkExpectCoversFixture(t, r.lines)
	var legacy, current int
	for _, l := range r.lines {
		if l.Kind != metrics.KindJob {
			continue
		}
		k := replayKey(l)
		e := replayExpect[k]
		if got := sched.Judge(r.facts(l)); got != e.want {
			t.Errorf("%s (%s): %s, want %s", k, e.shape, got, e.want)
		}
		if !is04(l) {
			legacy++
			continue
		}
		current++
		rec, ok := recordedVerdict(l.Outcome)
		if !ok {
			t.Errorf("%s (%s): outcome %q has no verdict", k, e.shape, l.Outcome)
		} else if got := sched.Judge(FactsFromLine(l)); got != rec {
			t.Errorf("%s (%s): recorded %s (%s), judged %s", k, e.shape, rec, l.Outcome, got)
		}
	}
	if legacy == 0 || current == 0 {
		t.Fatalf("the fixture needs lines from before and after 0.4: %d, %d", legacy, current)
	}
}

// A run's verdict is the fold of its jobs' verdicts. For a 0.4 run the outcome it recorded must be that fold too. An
// older run's outcome came from older rules; the table says what 0.4 makes of it.
func TestReplayRunLines(t *testing.T) {
	r := newReplayLog(readReplay(t, "testdata/replay.jsonl", true))
	checkExpectCoversFixture(t, r.lines)
	runs := 0
	for _, l := range r.lines {
		if l.Kind != metrics.KindRun {
			continue
		}
		runs++
		k := replayKey(l)
		e := replayExpect[k]
		got := r.fold(l)
		if got != e.want {
			t.Errorf("%s (%s): fold %s, want %s", k, e.shape, got, e.want)
		}
		if atLeast(l.Idem, 0, 4) {
			if rec, ok := recordedVerdict(l.Outcome); !ok || rec != got {
				t.Errorf("%s (%s): recorded %q, fold %s", k, e.shape, l.Outcome, got)
			}
		}
	}
	if runs == 0 {
		t.Fatal("no run lines")
	}
}

// FactsFromLine reads each fact from its own field, and from nothing else.
func TestFactsFromLine(t *testing.T) {
	one := 1
	base := sched.JobFacts{Mode: "enforce", Started: true}
	for _, c := range []struct {
		name string
		edit func(*metrics.Line)
		want func(*sched.JobFacts)
	}{
		{"nothing", func(*metrics.Line) {}, func(*sched.JobFacts) {}},
		{"notStarted", func(l *metrics.Line) { l.NotStarted = true }, func(f *sched.JobFacts) { f.Started = false }},
		{"couldNotStart", func(l *metrics.Line) { l.CouldNotStart = true }, func(f *sched.JobFacts) { f.StartFailed = true }},
		{"exit", func(l *metrics.Line) { l.Exit = &one }, func(f *sched.JobFacts) { f.Exit = &one }},
		{"stop", func(l *metrics.Line) { l.Stop = "no-progress" }, func(f *sched.JobFacts) { f.Stop = "no-progress" }},
		{"hung", func(l *metrics.Line) { l.Hung = true }, func(f *sched.JobFacts) { f.Hung = true }},
		{"net", func(l *metrics.Line) { l.Net = true }, func(f *sched.JobFacts) { f.Net = true }},
		{"oom", func(l *metrics.Line) { l.OOM = true }, func(f *sched.JobFacts) { f.OOM = true }},
		{"idemErr", func(l *metrics.Line) { l.IdemErr = true }, func(f *sched.JobFacts) { f.IdemError = true }},
		{"cancelled", func(l *metrics.Line) { l.Cancelled = true }, func(f *sched.JobFacts) { f.Cancelled = true }},
		{"older fields read nothing", func(l *metrics.Line) { l.TimedOut, l.Outcome, l.Attempt = true, "gate", 1 }, func(*sched.JobFacts) {}},
	} {
		l := metrics.Line{Kind: metrics.KindJob, Mode: "enforce"}
		c.edit(&l)
		want := base
		c.want(&want)
		got := FactsFromLine(l)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, want)
		}
		if l.Exit != nil && got.Exit == l.Exit {
			t.Errorf("%s: the facts share the line's exit", c.name)
		}
	}
}

// Review Focus 1: what the monitor writes is what Judge makes of what it writes. Each run drives the monitor through
// one shape of job end. Every job line's outcome must be Judge of its own facts, and every run line's the fold of its
// jobs. Every job line must record its lane, so that a development build's lines read with the 0.4 rules.
func TestMonitorLinesReplay(t *testing.T) {
	exit := func(n int) *int { return &n }
	type end struct {
		job string
		JobEnd
	}
	runs := []struct {
		name string
		jobs []end
		run  RunEnd
		want string // the run line's outcome
	}{
		{"pass", []end{{"unit", JobEnd{OK: true, Exit: exit(0)}}}, RunEnd{OK: true, Total: 1}, sched.OutcomePass},
		{"OK alone reads as exit 0 (idem lock)", []end{{"unit", JobEnd{OK: true}}}, RunEnd{OK: true, Total: 1}, sched.OutcomePass},
		{"own failure beside a pass", []end{{"unit", JobEnd{Exit: exit(1)}}, {"lint", JobEnd{OK: true, Exit: exit(0)}}},
			RunEnd{Total: 2, Passed: 1}, sched.OutcomeGate},
		{"failure at the deadline", []end{{"unit", JobEnd{Exit: exit(2)}}, {"e2e", JobEnd{TimedOut: true, Stop: "run-deadline"}}},
			RunEnd{Total: 2, DeadlineHit: true}, sched.OutcomeCancelledDead},
		{"memory kill in observe", []end{{"e2e", JobEnd{Resource: true}}, {"unit", JobEnd{OK: true, Exit: exit(0)}}},
			RunEnd{Total: 2, Passed: 1}, sched.OutcomeResource},
		// The run's class is 0.3.2's: a memory kill classes the run resource also beside a failure, and at the run
		// deadline; a refusal for room is machine-busy whatever the jobs said.
		{"memory kill beside a failure", []end{{"e2e", JobEnd{Resource: true}}, {"unit", JobEnd{Exit: exit(1)}}},
			RunEnd{Total: 2}, sched.OutcomeResource},
		{"memory kill beside a failure at the deadline", []end{{"e2e", JobEnd{Resource: true}}, {"unit", JobEnd{Exit: exit(1)}}},
			RunEnd{Total: 2, DeadlineHit: true}, sched.OutcomeResource},
		{"refused for room after a memory kill", []end{{"e2e", JobEnd{Resource: true}}}, RunEnd{Busy: true, Total: 1},
			sched.OutcomeBusy},
		{"memory kill, then the retry passes", []end{{"e2e", JobEnd{Resource: true}}, {"e2e", JobEnd{OK: true, Exit: exit(0), Attempt: 1}}},
			RunEnd{OK: true, Total: 1, Passed: 1}, sched.OutcomePass},
		{"clock stop", []end{{"e2e", JobEnd{TimedOut: true, Stop: "timeout"}}}, RunEnd{Stop: "timeout", Total: 1},
			sched.OutcomeNotTested},
		{"cancelled beside a failure", []end{{"unit", JobEnd{Exit: exit(1)}}, {"e2e", JobEnd{Cancelled: true}}},
			RunEnd{Total: 2}, sched.OutcomeGate},
		{"not started at the deadline", []end{{"unit", JobEnd{OK: true, Exit: exit(0)}}, {"e2e", JobEnd{NotStarted: true}}},
			RunEnd{Stop: "run-deadline", Total: 2, Passed: 1, NotStarted: 1}, sched.OutcomeNotTested},
		{"interrupt beside a failure", []end{{"unit", JobEnd{Exit: exit(1)}}, {"e2e", JobEnd{Stop: "interrupt"}}},
			RunEnd{Stop: "interrupt", Total: 2}, sched.OutcomeNotTested},
		{"idem failed after exit 0", []end{{"build", JobEnd{Exit: exit(0), IdemErr: true}}}, RunEnd{Total: 1},
			sched.OutcomeNotTested},
		{"idem failed after exit 1", []end{{"build", JobEnd{Exit: exit(1), IdemErr: true}}}, RunEnd{Total: 1}, sched.OutcomeGate},
		{"could not start", []end{{"e2e", JobEnd{NotStarted: true, CouldNotStart: true}}}, RunEnd{Total: 1},
			sched.OutcomeNotTested},
		{"a job with no line", []end{{"unit", JobEnd{OK: true, Exit: exit(0)}}}, RunEnd{Total: 2, Passed: 1}, sched.OutcomeNotTested},
		{"nothing left to run (a reuse)", nil, RunEnd{OK: true}, sched.OutcomePass},
	}
	dir := t.TempDir()
	for i, c := range runs {
		m := newMon(t, nil, nil)
		m.MetricsDir, m.RunID, m.Idem = dir, fmt.Sprintf("r%d", i), "0.0.0-dev"
		for _, j := range c.jobs {
			s, err := m.Enter(context.Background(), job(j.job), false, nil)
			if err != nil || s == nil {
				t.Fatal(s, err)
			}
			s.Done(j.JobEnd)
		}
		if got := m.Finish(c.run); got != c.want {
			t.Errorf("%s: run outcome %q, want %q", c.name, got, c.want)
		}
	}
	ls, err := metrics.Read(dir, t0.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	r := newReplayLog(ls)
	jobs, want := 0, 0
	for _, c := range runs {
		want += len(c.jobs)
	}
	for _, l := range ls {
		n, _ := strconv.Atoi(strings.TrimPrefix(l.Run, "r"))
		name := runs[n].name
		rec, ok := recordedVerdict(l.Outcome)
		if !ok {
			t.Errorf("%s: %s line outcome %q names no verdict", name, l.Kind, l.Outcome)
			continue
		}
		if l.Kind == metrics.KindRun {
			if got := r.fold(l); got != rec {
				t.Errorf("%s: run recorded %s (%s), fold %s", name, rec, l.Outcome, got)
			}
			continue
		}
		jobs++
		if l.Lane == "" || !is04(l) {
			t.Errorf("%s: %s line records no lane: read with the old rules", name, l.Job)
		}
		if got := sched.Judge(FactsFromLine(l)); got != rec {
			t.Errorf("%s: %s recorded %s (%s), judged %s", name, l.Job, rec, l.Outcome, got)
		}
	}
	if jobs != want {
		t.Errorf("%d job lines, want %d", jobs, want)
	}
}

// TestReplayRealLog replays a real metrics file: IDEM_REPLAY_LOG=~/.local/state/idem/metrics/2026-12.jsonl. It
// checks P1 and P2 on every job line, and for a 0.4 line that its recorded outcome is its verdict, and prints what 0.4
// makes of each recorded outcome. Never commit a real log.
func TestReplayRealLog(t *testing.T) {
	path := os.Getenv("IDEM_REPLAY_LOG")
	if path == "" {
		t.Skip("set IDEM_REPLAY_LOG to a metrics file to replay it")
	}
	r := newReplayLog(readReplay(t, path, false))
	table := map[string]map[sched.Verdict]int{}
	jobs := 0
	for i, l := range r.lines {
		if l.Kind != metrics.KindJob {
			continue
		}
		jobs++
		f := r.facts(l)
		v := sched.Judge(f)
		if err := verdictProperties(f, v); err != nil {
			t.Errorf("line %d (%s %s, idem %s): %v", i, l.Repo, l.Job, l.Idem, err)
		}
		if is04(l) {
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
	fmt.Fprintf(&b, "%d job lines of %d\nrecorded outcome -> 0.4 verdict: count\n", jobs, len(r.lines))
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

// replayLog is a metrics file's lines and what reading its older lines needs: the runs, before 0.3.0, that the run
// deadline cancelled (keyed repo/run). Lines of those versions have no timedOut mark, so a job that did not pass in
// such a run was stopped by the deadline.
type replayLog struct {
	lines    []metrics.Line
	deadline map[string]bool
}

func newReplayLog(lines []metrics.Line) replayLog {
	r := replayLog{lines: lines, deadline: map[string]bool{}}
	for _, l := range lines {
		if l.Kind == metrics.KindRun && !atLeast(l.Idem, 0, 3) && l.Outcome == sched.OutcomeCancelledDead {
			r.deadline[l.Repo+"/"+l.Run] = true
		}
	}
	return r
}

// facts reads a job line: a 0.4 line records its facts, an older one is read by legacyFacts.
func (r replayLog) facts(l metrics.Line) sched.JobFacts {
	if is04(l) {
		return FactsFromLine(l)
	}
	return legacyFacts(l, r.deadline[l.Repo+"/"+l.Run])
}

// is04 reports whether a line records 0.4's facts: written by idem 0.4 or later, or by a development build that
// records a lane or an exit (every 0.4 job line records its lane, design §4.8.9).
func is04(l metrics.Line) bool {
	return atLeast(l.Idem, 0, 4) || l.Lane != "" || l.Exit != nil
}

// legacyFacts reads a job line written before 0.4, which records no exit code and no hang:
//   - a not-started mark means the job never started;
//   - timedOut or a stop is a stop, and so is not passing in a run the deadline cancelled before 0.3.0;
//   - 0 ms with no CPU and no pass means Docker could not start the container, and so does 0.3.0's unrounded CPU
//     grant on a job with no samples that did not pass (Docker refused its --cpus);
//   - a pass is exit 0, a gate or load-affected outcome with no stop is the job's own non-zero exit, and a resource
//     outcome is a memory kill.
func legacyFacts(l metrics.Line, inDeadlineRun bool) sched.JobFacts {
	f := sched.JobFacts{Mode: l.Mode, Started: !l.NotStarted, Cancelled: l.Cancelled, Stop: l.Stop}
	if f.Stop == "" && l.TimedOut {
		f.Stop = "timeout" // before 0.3.2 the line did not say which clock; both are not tested
	}
	if f.Stop == "" && inDeadlineRun && l.Outcome != sched.OutcomePass {
		f.Stop = "run-deadline"
	}
	if l.DurMs == 0 && l.PeakCPU == 0 && l.Outcome != sched.OutcomePass {
		f.StartFailed = true
	}
	if l.Idem == "0.3.0" && l.GrantCPU > 0 && l.PeakCPU == 0 && l.CPUMean == 0 && l.Outcome != sched.OutcomePass &&
		math.Abs(l.GrantCPU*100-math.Round(l.GrantCPU*100)) > 1e-6 {
		f.StartFailed = true // that release's exact bug: Docker refused a --cpus finer than 0.01 core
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

// fold is a run's verdict from its jobs' lines, the last attempt of each job counting: a signal or a refusal for room
// makes it not tested (design §7.1, §4.8.5); else a memory kill makes a resource run, also beside a failure (the run
// classes of 0.3.2); else any failure makes a failed run; else a job not tested or not started, or a stop, makes it
// not tested; else it passed. A run with a job that has no line is not tested: it is never a pass (design §4.8.5). A
// run with no job to run (a reuse with no live jobs) passed.
func (r replayLog) fold(run metrics.Line) sched.Verdict {
	if run.Stop == "interrupt" || run.Outcome == sched.OutcomeBusy {
		return sched.VerdictNotTested
	}
	last := map[string]metrics.Line{}
	for _, j := range r.lines {
		if j.Kind != metrics.KindJob || j.Repo != run.Repo || j.Run != run.Run {
			continue
		}
		if prev, ok := last[j.Job]; !ok || j.Attempt >= prev.Attempt {
			last[j.Job] = j
		}
	}
	seen := map[sched.Verdict]bool{}
	for _, j := range last {
		seen[sched.Judge(r.facts(j))] = true
	}
	switch {
	case seen[sched.VerdictResource]:
		return sched.VerdictResource
	case seen[sched.VerdictFailure]:
		return sched.VerdictFailure
	case seen[sched.VerdictNotTested], run.JobsNotStarted > 0, run.JobsTotal > len(last), run.Stop != "":
		return sched.VerdictNotTested
	}
	return sched.VerdictPass
}

// atLeast reports whether idem version v is major.minor or later. A development build ("0.0.0-dev") is older than
// any release.
func atLeast(v string, major, minor int) bool {
	parts := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	if len(parts) < 2 {
		return false
	}
	ma, err1 := strconv.Atoi(parts[0])
	mi, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && (ma > major || ma == major && mi >= minor)
}

// replayKey names a fixture line in replayExpect: run/job for a job line (run/job#n for attempt n), run/ for a run.
func replayKey(l metrics.Line) string {
	if l.Kind == metrics.KindRun {
		return l.Run + "/"
	}
	if l.Attempt > 0 {
		return fmt.Sprintf("%s/%s#%d", l.Run, l.Job, l.Attempt)
	}
	return l.Run + "/" + l.Job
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
	for n := 1; sc.Scan(); n++ {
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

// checkExpectCoversFixture fails unless every fixture line has its own key in replayExpect and every key names a
// line.
func checkExpectCoversFixture(t *testing.T, lines []metrics.Line) {
	t.Helper()
	seen := map[string]bool{}
	for _, l := range lines {
		k := replayKey(l)
		if seen[k] {
			t.Fatalf("two fixture lines have the key %s", k)
		}
		seen[k] = true
		if _, ok := replayExpect[k]; !ok {
			t.Fatalf("%s has no expectation", k)
		}
	}
	for k := range replayExpect {
		if !seen[k] {
			t.Fatalf("%s names no fixture line", k)
		}
	}
}
