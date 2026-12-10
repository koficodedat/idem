package core_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// The crash test of plan 12.2: kill the engine at every write, restart from what is on disk, and check that each run
// ends once with one final post.

// scenario is the hub's afternoon. Cap 3 makes some runs wait. Each step may fail with ErrKilled.
type scenario struct {
	t      *testing.T
	base   core.Store
	clock  *hubtest.Clock
	gh     *hubtest.GitHub
	worker *hubtest.Worker
	sp     *hubtest.Spawner
	eng    *core.Engine
	ks     *hubtest.KillStore
}

var scenarioSettings = policy.Settings{Cap: 3}

func newScenario(t *testing.T, base core.Store) *scenario {
	clk := hubtest.NewClock(epoch)
	w := hubtest.NewWorker().
		On(hex40("B"), hubtest.NotTested("timeout"), hubtest.Pass("b-ok")).
		On(hex40("C"), hubtest.Fail("failed: e2e")).
		On(hex40("H"), hubtest.Error("bump the image"))
	return &scenario{t: t, base: base, clock: clk, gh: &hubtest.GitHub{Clock: clk}, worker: w}
}

// boot starts a new engine on the shared disk. A kill store wraps it when killAt is set.
func (s *scenario) boot(killAt int, after bool) error {
	s.sp = &hubtest.Spawner{}
	var st core.Store = s.base
	s.ks = nil
	if killAt > 0 {
		s.ks = hubtest.NewKillStore(s.base, killAt, after)
		st = s.ks
	}
	s.eng = core.New(core.Options{
		Store: st, Worker: s.worker, Poster: s.gh, Clock: s.clock, Settings: scenarioSettings, Spawn: s.sp.Spawn,
		OnError: func(err error) {
			if !errors.Is(err, hubtest.ErrKilled) {
				s.t.Errorf("engine reported: %v", err)
			}
		},
	})
	return s.eng.Start(context.Background())
}

func (s *scenario) submit(tag, branch, tree string) func() error {
	return func() error {
		_, err := s.eng.Submit(sub(tag, branch, tree))
		s.clock.Advance(time.Second)
		return err
	}
}

func (s *scenario) runOne() error {
	s.sp.RunNext()
	return s.dead()
}

func (s *scenario) flush() error {
	if _, err := s.eng.Flush(context.Background()); err != nil {
		return err
	}
	return s.dead()
}

// dead turns "the store was killed during a background step" into an error for the driver.
func (s *scenario) dead() error {
	if s.ks != nil && s.ks.Dead() {
		return hubtest.ErrKilled
	}
	return nil
}

func (s *scenario) steps() []func() error {
	return []func() error{
		s.submit("A", "f1", "T1"),
		s.submit("B", "f2", "T2"),
		s.submit("C", "f3", "T3"),
		s.submit("D", "f1", "T4"), // supersedes A, which is already preparing
		s.submit("E", "main", "T5"),
		s.submit("F", "f4", "T2"), // the tree of B: attaches to it
		s.submit("G", "f5", "T6"),
		s.submit("H", "f5", "T7"), // drops G, which still waits
		s.flush,
		s.runOne, s.runOne, s.flush, s.runOne, s.runOne, s.flush,
	}
}

// converge runs and posts until nothing is left, advancing the fake clock between rounds.
func (s *scenario) converge() {
	s.t.Helper()
	for i := 0; i < 200; i++ {
		s.sp.RunAll()
		if _, err := s.eng.Flush(context.Background()); err != nil {
			s.t.Fatal(err)
		}
		if s.sp.Pending() == 0 && s.undelivered() == 0 {
			return
		}
		s.clock.Advance(time.Minute)
	}
	s.t.Fatal("did not converge")
}

func (s *scenario) undelivered() int {
	es, err := s.base.ListOutbox()
	if err != nil {
		s.t.Fatal(err)
	}
	n := 0
	for _, e := range es {
		if !e.Delivered {
			n++
		}
	}
	return n
}

// play runs the steps, killing the engine at the killAt-th write. It returns the number of writes the first life
// made and whether it died.
func (s *scenario) play(killAt int, after bool) (writes int, died bool) {
	s.t.Helper()
	steps := s.steps()
	next := 0
	if err := s.boot(killAt, after); err != nil {
		if !errors.Is(err, hubtest.ErrKilled) {
			s.t.Fatal(err)
		}
	}
	for next < len(steps) && !s.deadNow() {
		if err := steps[next](); err != nil {
			if !errors.Is(err, hubtest.ErrKilled) {
				s.t.Fatalf("step %d: %v", next, err)
			}
			break
		}
		next++
	}
	writes, died = s.writes(), s.deadNow()
	// Restart from disk, with no kill, and finish the afternoon: the caller of the step that failed tries again.
	if err := s.boot(0, false); err != nil {
		s.t.Fatal(err)
	}
	for ; next < len(steps); next++ {
		if err := steps[next](); err != nil {
			s.t.Fatalf("step %d after the restart: %v", next, err)
		}
	}
	s.converge()
	return writes, died
}

func (s *scenario) deadNow() bool { return s.ks != nil && s.ks.Dead() }
func (s *scenario) writes() int {
	if s.ks == nil {
		return 0
	}
	return s.ks.Writes()
}

// check holds after every scenario: each run ended once and posted its one final status.
func (s *scenario) check(label string) {
	s.t.Helper()
	runs, _, err := s.base.LoadRuns()
	if err != nil {
		s.t.Fatal(err)
	}
	want := map[string]struct {
		outcomes []api.Outcome
		state    api.PostState
		text     string
	}{
		"A": {[]api.Outcome{api.OutcomeSuperseded}, api.PostError, "cancelled: superseded by " + hex40("D")[:7]},
		"B": {[]api.Outcome{api.OutcomePass}, api.PostSuccess, "b-ok"},
		"C": {[]api.Outcome{api.OutcomeFailure}, api.PostFailure, "failed: e2e"},
		"D": {[]api.Outcome{api.OutcomePass}, api.PostSuccess, "ok"},
		"E": {[]api.Outcome{api.OutcomePass}, api.PostSuccess, "ok"},
		"F": {[]api.Outcome{api.OutcomePass}, api.PostSuccess, "b-ok"},
		"G": {[]api.Outcome{api.OutcomeSuperseded}, api.PostError, "cancelled: superseded by " + hex40("H")[:7]},
		"H": {[]api.Outcome{api.OutcomeError}, api.PostError, "not tested: bump the image"},
	}
	for tag, w := range want {
		sha := hex40(tag)
		var mine []api.Run
		for _, r := range runs {
			if r.Sha == sha {
				mine = append(mine, r)
			}
		}
		if len(mine) != 1 {
			s.t.Fatalf("%s: run %s has %d runs", label, tag, len(mine))
		}
		r := mine[0]
		if r.State != api.StateDone || r.Outcome != w.outcomes[0] {
			s.t.Errorf("%s: run %s is %s/%s, want done/%s (%+v)", label, tag, r.State, r.Outcome, w.outcomes[0], r)
		}
		if r.Restarts > 3 {
			s.t.Errorf("%s: run %s restarted %d times", label, tag, r.Restarts)
		}
		posts := s.gh.Accepted(sha)
		var finals []api.OutboxEntry
		for _, p := range posts {
			if p.Final() {
				finals = append(finals, p)
			}
		}
		if len(finals) != 1 {
			s.t.Errorf("%s: run %s has %d final posts: %+v", label, tag, len(finals), posts)
			continue
		}
		if f := finals[0]; f.State != w.state || f.Text != w.text {
			s.t.Errorf("%s: run %s final post is %s %q, want %s %q", label, tag, f.State, f.Text, w.state, w.text)
		}
		if !posts[len(posts)-1].Final() {
			s.t.Errorf("%s: run %s: a post came after the final one: %+v", label, tag, posts)
		}
	}
	if len(runs) != len(want) {
		s.t.Errorf("%s: %d runs, want %d", label, len(runs), len(want))
	}
	if s.gh.Repeats > 1 {
		s.t.Errorf("%s: %d repeated posts; one crash can repeat at most one", label, s.gh.Repeats)
	}
	if es, _ := s.base.ListOutbox(); len(es) != 0 {
		s.t.Errorf("%s: %d outbox files left after every run is done", label, len(es))
	}
}

func TestNoKillEndsEveryRunOnce(t *testing.T) {
	s := newScenario(t, hubtest.NewMemStore())
	writes, died := s.play(0, false)
	if died || writes != 0 {
		t.Fatalf("died=%v", died)
	}
	s.check("no kill")
	// A restart after everything finished changes nothing and posts nothing.
	calls := s.gh.CallCount()
	if err := s.boot(0, false); err != nil {
		t.Fatal(err)
	}
	s.converge()
	if s.gh.CallCount() != calls {
		t.Fatalf("a restart posted %d more times", s.gh.CallCount()-calls)
	}
	s.check("restart after the end")
}

// total counts the writes of a whole first life, so the kill loop knows where to stop.
func totalWrites(t *testing.T) int {
	s := newScenario(t, hubtest.NewMemStore())
	s.boot(1<<30, false)
	for _, step := range s.steps() {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	return s.ks.Writes()
}

func TestKillAtEveryWriteEachRunEndsOnceWithOneFinalPost(t *testing.T) {
	total := totalWrites(t)
	if total < 40 {
		t.Fatalf("only %d writes: the scenario is too small to mean anything", total)
	}
	for _, after := range []bool{false, true} {
		for n := 1; n <= total+2; n++ {
			label := fmt.Sprintf("kill at write %d (write lands: %v)", n, after)
			s := newScenario(t, hubtest.NewMemStore())
			_, died := s.play(n, after)
			s.check(label)
			if n <= total && !died {
				// A later life can make fewer writes than the first one planned; that is fine, but a kill inside
				// the first life's range must normally land.
				t.Logf("%s: the kill point was not reached", label)
			}
		}
	}
}

// The same on a real disk, at a few points: the files, fsync and rename are the real ones.
func TestKillOnRealDiskAtSomeWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("real fsyncs are slow")
	}
	total := totalWrites(t)
	for _, n := range []int{3, total / 3, 2 * total / 3, total - 1} {
		for _, after := range []bool{false, true} {
			s := newScenario(t, diskStore(t))
			s.play(n, after)
			s.check(fmt.Sprintf("disk, kill at write %d (lands: %v)", n, after))
		}
	}
}
