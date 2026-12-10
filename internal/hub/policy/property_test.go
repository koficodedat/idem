package policy

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// sim drives Step with random events and checks the plan's rules (12.2) after every decision. Seeds are fixed, so a
// failure reproduces.
type sim struct {
	t    *testing.T
	rng  *rand.Rand
	set  Settings
	now  time.Time
	runs []api.Run
	n    int
	seed uint64
}

var (
	simRepos  = []string{"/w/alpha/.git", "/w/beta/.git"}
	simRefs   = []string{"refs/heads/main", "refs/heads/f1", "refs/heads/f2"}
	simTrees  = []string{"t1", "t2", "t3"}
	simReason = []string{"timeout", "docker-down", "memory"}
)

func (s *sim) failf(format string, args ...any) {
	s.t.Helper()
	s.t.Fatalf("seed %d, run count %d: %s", s.seed, len(s.runs), fmt.Sprintf(format, args...))
}

func (s *sim) find(id string) int {
	for i := range s.runs {
		if s.runs[i].ID == id {
			return i
		}
	}
	return -1
}

func (s *sim) pick(f func(api.Run) bool) (api.Run, bool) {
	var c []api.Run
	for _, r := range s.runs {
		if f(r) {
			c = append(c, r)
		}
	}
	if len(c) == 0 {
		return api.Run{}, false
	}
	return c[s.rng.IntN(len(c))], true
}

func (s *sim) submit() {
	s.n++
	// The ref and the default-branch flag vary separately: a ref may be flagged on one run and not on another.
	ref := simRefs[s.rng.IntN(len(simRefs))]
	class := []api.Class{api.ClassNormal, api.ClassNormal, api.ClassHeld, api.ClassReuse}[s.rng.IntN(4)]
	r := api.Run{
		ID: fmt.Sprintf("r%03d", s.n), Proto: api.Proto, Sha: fmt.Sprintf("sha%03d", s.n),
		Repo: api.RepoRef{CommonDir: simRepos[s.rng.IntN(len(simRepos))]},
		Tree: simTrees[s.rng.IntN(len(simTrees))], Ref: ref, Class: class,
		DefaultBranch: s.rng.IntN(4) == 0, State: api.StateQueued, Submitted: s.now,
	}
	if _, dup := FindDuplicate(s.runs, r.Repo.CommonDir, r.Sha); dup {
		s.failf("generated a duplicate")
	}
	s.runs = append(s.runs, r)
	s.step(Submitted{})
}

func (s *sim) event() {
	s.now = s.now.Add(time.Second)
	switch k := s.rng.IntN(10); {
	case k < 4:
		s.submit()
	case k < 7:
		if r, ok := s.pick(func(r api.Run) bool { return r.State.Active() }); ok {
			s.step(Finished{RunID: r.ID, Verdict: s.verdict()})
		}
	case k == 7:
		if r, ok := s.pick(func(r api.Run) bool { return r.State == api.StatePreparing }); ok {
			s.step(Started{RunID: r.ID})
		}
	case k == 8:
		if s.rng.IntN(3) == 0 {
			s.step(Recovered{})
		} else if r, ok := s.pick(func(api.Run) bool { return true }); ok {
			s.step(Cancel{RunID: r.ID})
		}
	default:
		s.step(BranchDeleted{CommonDir: simRepos[s.rng.IntN(2)], Ref: simRefs[s.rng.IntN(3)]})
	}
	s.completePosting()
}

func (s *sim) verdict() api.Verdict {
	kinds := []api.VerdictKind{api.VerdictPass, api.VerdictFailure, api.VerdictNotTested, api.VerdictNotTested, api.VerdictError}
	return api.Verdict{Kind: kinds[s.rng.IntN(len(kinds))], Reason: simReason[s.rng.IntN(len(simReason))]}
}

// completePosting stands in for the outbox: some posting runs become done.
func (s *sim) completePosting() {
	for i := range s.runs {
		if s.runs[i].State == api.StatePosting && s.rng.IntN(3) == 0 {
			s.runs[i] = Apply(s.runs[i], Decision{Op: OpDone, RunID: s.runs[i].ID}, s.now)
		}
	}
}

func (s *sim) step(ev Event) {
	snap := cloneRuns(s.runs)
	set := s.set
	set.Live = map[string]bool{} // workers still stopping hold slots too
	for _, r := range s.runs {
		if s.rng.IntN(6) == 0 {
			set.Live[r.ID] = true
		}
	}
	ds := Step(s.runs, ev, set, s.now)
	for _, d := range ds {
		i := s.find(d.RunID)
		if i < 0 {
			s.failf("decision for an unknown run: %+v", d)
		}
		s.checkDecision(s.runs[i], d)
		before := s.runs[i]
		s.runs[i] = Apply(s.runs[i], d, s.now)
		s.checkMove(before, s.runs[i], d)
	}
	s.checkWorld(snap)
}

func (s *sim) checkDecision(r api.Run, d Decision) {
	s.t.Helper()
	if r.State.Terminal() {
		s.failf("a decision for a done run: %+v on %+v", d, r)
	}
	switch d.Op {
	case OpFinish, OpInterrupt:
		if r.State == api.StatePosting || r.Outcome != api.OutcomeNone {
			s.failf("run %s ends twice: %+v", r.ID, d)
		}
		if d.Outcome == api.OutcomeSuperseded {
			s.checkSupersede(r, d)
			if d.Op == OpInterrupt && s.set.KeepRunning {
				s.failf("interrupted a running run with KeepRunning on: %+v", d)
			}
		}
	case OpRequeue:
		if !d.Restart {
			for _, q := range r.Requeued {
				if q == d.Reason {
					s.failf("run %s requeued twice for %q", r.ID, d.Reason)
				}
			}
		}
	case OpDispatch:
		if r.State != api.StateQueued || r.AttachedTo != "" {
			s.failf("dispatched %+v", r)
		}
	}
}

// Rules: never on the default branch; never when the new push has the same tree.
func (s *sim) checkSupersede(r api.Run, d Decision) {
	s.t.Helper()
	if r.DefaultBranch {
		s.failf("superseded a default-branch run: %+v", r)
	}
	for _, n := range s.runs {
		if n.Sha == d.By {
			if n.Tree == r.Tree {
				s.failf("superseded %s although %s has the same tree", r.ID, n.ID)
			}
			if n.Ref != r.Ref || n.Repo.CommonDir != r.Repo.CommonDir {
				s.failf("superseded %s by a push to another branch or repo", r.ID)
			}
			return
		}
	}
	s.failf("superseded by an unknown sha %q", d.By)
}

func (s *sim) checkMove(before, after api.Run, d Decision) {
	s.t.Helper()
	if after.Attempt > MaxAttempts {
		s.failf("run %s requeued %d times, cap %d", after.ID, after.Attempt, MaxAttempts)
	}
	if after.Restarts > 3 {
		s.failf("run %s restarted %d times", after.ID, after.Restarts)
	}
	if len(after.Requeued) != len(uniq(after.Requeued)) {
		s.failf("run %s requeued twice for one reason: %v", after.ID, after.Requeued)
	}
	if before.State == api.StatePosting && after.Outcome != before.Outcome {
		s.failf("the outcome of a posting run changed: %+v -> %+v", before, after)
	}
}

func uniq(v []string) map[string]bool {
	m := map[string]bool{}
	for _, x := range v {
		m[x] = true
	}
	return m
}

// checkWorld holds after every event.
func (s *sim) checkWorld(before []api.Run) {
	s.t.Helper()
	active := 0
	for _, r := range s.runs {
		if r.State.Active() {
			active++
			if r.AttachedTo != "" {
				s.failf("an attached run is active: %+v", r)
			}
		}
		if (r.State == api.StatePosting || r.State == api.StateDone) && r.Outcome == api.OutcomeNone {
			s.failf("run %s is %s without an outcome", r.ID, r.State)
		}
		if (r.State == api.StateQueued || r.State.Active()) && r.Outcome != api.OutcomeNone {
			s.failf("run %s is %s with outcome %s", r.ID, r.State, r.Outcome)
		}
	}
	if active > DefaultSettings().Cap {
		s.failf("%d active runs, cap %d", active, DefaultSettings().Cap)
	}
	for _, b := range before {
		if b.State.Terminal() {
			if a := s.runs[s.find(b.ID)]; !reflect.DeepEqual(a, b) {
				s.failf("a done run changed: %+v -> %+v", b, a)
			}
		}
	}
}

func TestPolicyProperties(t *testing.T) {
	for seed := uint64(1); seed <= 300; seed++ {
		s := &sim{t: t, seed: seed, rng: rand.New(rand.NewPCG(seed, 7)), set: DefaultSettings(), now: t0}
		for i := 0; i < 120; i++ {
			s.event()
		}
	}
}

func TestPolicyPropertiesWithKeepRunning(t *testing.T) {
	for seed := uint64(1); seed <= 100; seed++ {
		set := DefaultSettings()
		set.KeepRunning = true
		s := &sim{t: t, seed: seed, rng: rand.New(rand.NewPCG(seed, 9)), set: set, now: t0}
		for i := 0; i < 120; i++ {
			s.event()
		}
	}
}

// Heavy order is FIFO with held first: whatever mix of runs, the dispatched ones are the first in that order.
func TestDispatchOrderIsHeldThenFIFO(t *testing.T) {
	for seed := uint64(1); seed <= 200; seed++ {
		rng := rand.New(rand.NewPCG(seed, 3))
		var runs []api.Run
		for i := 0; i < 12; i++ {
			r := mk(fmt.Sprintf("r%02d", i), rng.IntN(20), ref(fmt.Sprintf("b%d", i)))
			if rng.IntN(4) == 0 {
				r.Class = api.ClassHeld
			}
			runs = append(runs, r)
		}
		cap := 1 + rng.IntN(6)
		ds := Step(runs, Tick{}, Settings{Cap: cap}, t0)
		order := Order(runs)
		if len(ds) != cap {
			t.Fatalf("seed %d: dispatched %d, want %d", seed, len(ds), cap)
		}
		for i, d := range ds {
			if d.RunID != order[i].ID {
				t.Fatalf("seed %d: dispatch %d is %s, order says %s", seed, i, d.RunID, order[i].ID)
			}
		}
		for i := 1; i < len(order); i++ {
			a, b := order[i-1], order[i]
			if rankOf(a) > rankOf(b) || rankOf(a) == rankOf(b) && a.Submitted.After(b.Submitted) {
				t.Fatalf("seed %d: %s before %s breaks held-then-FIFO", seed, a.ID, b.ID)
			}
		}
	}
}
