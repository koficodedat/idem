package sched

import (
	"math/rand/v2"
	"testing"
)

func code(n int) *int { return &n }

// started is a job whose step container started and exited by itself, in observe.
func started(exit int) JobFacts { return JobFacts{Mode: "observe", Started: true, Exit: code(exit)} }

func TestJudgeTable(t *testing.T) {
	with := func(f JobFacts, edit func(*JobFacts)) JobFacts { edit(&f); return f }
	for _, c := range []struct {
		name string
		f    JobFacts
		want Verdict
	}{
		// Rule order, one row per rule.
		{"never started", JobFacts{Mode: "observe", Exit: code(1)}, VerdictNotTested},
		{"Docker could not start a container", with(started(1), func(f *JobFacts) { f.StartFailed = true }), VerdictNotTested},
		{"cancelled after another job failed", with(started(1), func(f *JobFacts) { f.Cancelled = true }), VerdictNotTested},
		{"killed for memory", with(started(137), func(f *JobFacts) { f.OOM = true }), VerdictResource},
		{"killed for memory, then the clock", with(started(137), func(f *JobFacts) { f.OOM, f.Stop = true, "timeout" }), VerdictResource},
		{"interrupted", with(started(1), func(f *JobFacts) { f.Stop = "interrupt" }), VerdictNotTested},
		{"interrupted with the scheduler off", with(started(1), func(f *JobFacts) { f.Mode, f.Stop = "off", "interrupt" }), VerdictNotTested},
		{"off: its own timeout", with(started(1), func(f *JobFacts) { f.Mode, f.Stop, f.Exit = "off", "timeout", nil }), VerdictFailure},
		{"off: the run deadline", with(started(1), func(f *JobFacts) { f.Mode, f.Stop, f.Exit = "off", "run-deadline", nil }), VerdictFailure},
		{"observe: its own timeout", with(started(1), func(f *JobFacts) { f.Stop, f.Exit = "timeout", nil }), VerdictNotTested},
		{"enforce: its own timeout", with(started(1), func(f *JobFacts) { f.Mode, f.Stop, f.Exit = "enforce", "timeout", nil }), VerdictNotTested},
		{"observe: the run deadline", with(started(0), func(f *JobFacts) { f.Stop = "run-deadline" }), VerdictNotTested},
		{"no progress with the network on", with(started(1), func(f *JobFacts) { f.Stop, f.Hung, f.Net, f.Exit = "no-progress", true, true, nil }), VerdictNotTested},
		{"a stop this idem does not know", with(started(0), func(f *JobFacts) { f.Stop = "later" }), VerdictNotTested},
		{"hung, network off", with(started(1), func(f *JobFacts) { f.Hung, f.Exit = true, nil }), VerdictFailure},
		{"hung, network on, no stop recorded", with(started(1), func(f *JobFacts) { f.Hung, f.Net, f.Exit = true, true, nil }), VerdictNotTested},
		{"hung, network on, even with an exit", with(started(1), func(f *JobFacts) { f.Hung, f.Net = true, true }), VerdictNotTested},
		{"idem failed after a passing step", with(started(0), func(f *JobFacts) { f.IdemError = true }), VerdictNotTested},
		{"idem failed after a passing step, scheduler off", with(started(0), func(f *JobFacts) { f.Mode, f.IdemError = "off", true }), VerdictNotTested},
		{"idem failed after a failing step: the step's failure stands", with(started(1), func(f *JobFacts) { f.IdemError = true }), VerdictFailure},
		{"idem failed with no exit", with(started(1), func(f *JobFacts) { f.Exit, f.IdemError = nil, true }), VerdictNotTested},
		{"its own exit 1", started(1), VerdictFailure},
		{"its own exit 0", started(0), VerdictPass},
		{"started, no exit, nothing else known", JobFacts{Mode: "observe", Started: true}, VerdictNotTested},
		// Named cases.
		{"exit 125 from a started container is the step's own", started(125), VerdictFailure},
		{"exit 125 when Docker could not start it", with(started(125), func(f *JobFacts) { f.StartFailed = true }), VerdictNotTested},
		{"net does not matter to an exit", with(started(1), func(f *JobFacts) { f.Net = true }), VerdictFailure},
		{"off: its own exit", with(started(2), func(f *JobFacts) { f.Mode = "off" }), VerdictFailure},
		{"off: its own pass", with(started(0), func(f *JobFacts) { f.Mode = "off" }), VerdictPass},
	} {
		if got := Judge(c.f); got != c.want {
			t.Errorf("%s: %s, want %s (%+v)", c.name, got, c.want, c.f)
		}
	}
}

// randomFacts draws any combination, including a stop and a mode this idem does not know.
func randomFacts(r *rand.Rand) JobFacts {
	pick := func(s []string) string { return s[r.IntN(len(s))] }
	f := JobFacts{
		Mode:        pick([]string{"off", "observe", "enforce", ""}),
		Started:     r.IntN(2) == 0,
		StartFailed: r.IntN(4) == 0,
		Stop:        pick([]string{"", "", "timeout", "run-deadline", "interrupt", "no-progress", "later"}),
		Hung:        r.IntN(4) == 0,
		Net:         r.IntN(2) == 0,
		OOM:         r.IntN(6) == 0,
		IdemError:   r.IntN(6) == 0,
		Cancelled:   r.IntN(6) == 0,
	}
	if r.IntN(4) != 0 {
		f.Exit = code([]int{0, 0, 1, 2, 125, 137, -1}[r.IntN(7)])
	}
	return f
}

func clockStop(s string) bool { return s == "timeout" || s == "run-deadline" }

// P1: a failure is the code's own answer: its own non-zero exit with nothing else in the way, a hang with no network,
// or a clock stop with the scheduler off. An idem error after the step failed does not take the failure away.
func TestJudgeP1(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	var seen [3]int
	for range 10000 {
		f := randomFacts(r)
		if Judge(f) != VerdictFailure {
			continue
		}
		own := f.Exit != nil && *f.Exit != 0 && f.Started && !f.StartFailed && f.Stop == "" && !f.Cancelled && !f.OOM
		hung := f.Hung && !f.Net && f.Started && !f.Cancelled && !f.OOM
		off := f.Mode == "off" && clockStop(f.Stop)
		if !own && !hung && !off {
			t.Fatalf("failure without cause: %+v (exit %v)", f, deref(f.Exit))
		}
		for i, b := range []bool{own, hung, off} {
			if b {
				seen[i]++
			}
		}
	}
	if seen[0] == 0 || seen[1] == 0 || seen[2] == 0 {
		t.Fatalf("the generator missed a kind of failure (own, hung, off): %v", seen)
	}
}

// P2: a pass is a started job whose step exited 0 by itself, with no stop, no hang, no memory kill, no idem error,
// and nothing that kept it from starting or cut it short.
func TestJudgeP2(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	passes := 0
	for range 10000 {
		f := randomFacts(r)
		if Judge(f) != VerdictPass {
			continue
		}
		passes++
		if !f.Started || f.Exit == nil || *f.Exit != 0 || f.Stop != "" || f.Hung || f.StartFailed || f.Cancelled || f.OOM || f.IdemError {
			t.Fatalf("pass without cause: %+v (exit %v)", f, deref(f.Exit))
		}
	}
	if passes == 0 {
		t.Fatal("the generator never drew a pass")
	}
}

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}
