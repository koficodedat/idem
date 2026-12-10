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

	settings policy.Settings
	health   *hubtest.Health       // the engine's health source; nil: none
	plan     func() []func() error // the steps of the afternoon
	prepare  func()                // runs once the steps are done, before the final convergence (GitHub gets the sha)
	round    func()                // runs at the start of each round of the final convergence (the hub's own timers)
	verify   func(label string)    // what must hold at the end
}

var scenarioSettings = policy.Settings{Cap: 3}

func newScenario(t *testing.T, base core.Store) *scenario {
	clk := hubtest.NewClock(epoch)
	w := hubtest.NewWorker().
		On(hex40("B"), hubtest.NotTested("timeout"), hubtest.Pass("b-ok")).
		On(hex40("C"), hubtest.Fail("failed: e2e")).
		On(hex40("H"), hubtest.Error("bump the image"))
	s := &scenario{t: t, base: base, clock: clk, gh: &hubtest.GitHub{Clock: clk}, worker: w, settings: scenarioSettings}
	s.plan, s.verify = s.steps, s.check
	return s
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
	var hs core.HealthSource // not the typed nil of a scenario without one
	if s.health != nil {
		hs = s.health
	}
	s.eng = core.New(core.Options{
		Store: st, Worker: s.worker, Poster: s.gh, Clock: s.clock, Settings: s.settings, Spawn: s.sp.Spawn, Health: hs,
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
		if s.round != nil {
			s.round()
		}
		s.sp.RunAll()
		if _, err := s.eng.Flush(context.Background()); err != nil {
			s.t.Fatal(err)
		}
		if s.sp.Pending() == 0 && s.undelivered() == 0 {
			if s.round == nil {
				return
			}
			s.round() // a verdict of this round may have paused the hub: its timers decide whether anything is left to start
			if s.sp.Pending() == 0 && s.undelivered() == 0 {
				return
			}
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
	steps := s.plan()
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
	if s.prepare != nil {
		s.prepare()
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
func totalWrites(t *testing.T, mk func(*testing.T, core.Store) *scenario) int {
	s := mk(t, hubtest.NewMemStore())
	_ = s.boot(1<<30, false)
	for _, step := range s.plan() {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	return s.ks.Writes()
}

// killAtEveryWrite plays the scenario once for each write of its first life, in both modes (the write is lost, the
// write lands and the engine dies), and verifies the end state each time.
func killAtEveryWrite(t *testing.T, mk func(*testing.T, core.Store) *scenario, minWrites int) {
	total := totalWrites(t, mk)
	if total < minWrites {
		t.Fatalf("only %d writes: the scenario is too small to mean anything", total)
	}
	for _, after := range []bool{false, true} {
		for n := 1; n <= total+2; n++ {
			label := fmt.Sprintf("kill at write %d (write lands: %v)", n, after)
			s := mk(t, hubtest.NewMemStore())
			_, died := s.play(n, after)
			s.verify(label)
			if n <= total && !died {
				// A later life can make fewer writes than the first one planned; that is fine, but a kill inside
				// the first life's range must normally land.
				t.Logf("%s: the kill point was not reached", label)
			}
		}
	}
}

func TestKillAtEveryWriteEachRunEndsOnceWithOneFinalPost(t *testing.T) {
	killAtEveryWrite(t, newScenario, 40)
}

// The second afternoon: a run is cancelled while GitHub does not know the sha yet, the sha is pushed again (a new
// run retires the old error), merged onto a second remote, and a sha is merged onto the default branch.
func TestKillAtEveryWriteWithCancelRepushAndMerge(t *testing.T) {
	killAtEveryWrite(t, newMergeScenario, 25)
}

// The same on a real disk, at a few points: the files, fsync and rename are the real ones.
func TestKillOnRealDiskAtSomeWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("real fsyncs are slow")
	}
	total := totalWrites(t, newScenario)
	for _, n := range []int{3, total / 3, 2 * total / 3, total - 1} {
		for _, after := range []bool{false, true} {
			s := newScenario(t, diskStore(t))
			s.play(n, after)
			s.check(fmt.Sprintf("disk, kill at write %d (lands: %v)", n, after))
		}
	}
}

func newMergeScenario(t *testing.T, base core.Store) *scenario {
	clk := hubtest.NewClock(epoch)
	gh := &hubtest.GitHub{Clock: clk, Unknown: map[string]bool{hex40("A"): true}}
	s := &scenario{t: t, base: base, clock: clk, gh: gh, worker: hubtest.NewWorker(), settings: policy.Settings{Cap: 2}}
	s.plan, s.verify = s.mergeSteps, s.checkMerge
	s.prepare = func() { gh.Land(hex40("A")) }
	return s
}

func (s *scenario) submitRun(r api.Run) func() error {
	return func() error {
		_, err := s.eng.Submit(r)
		s.clock.Advance(time.Second)
		return err
	}
}

// cancelA cancels A's run if it has no outcome yet.
func (s *scenario) cancelA() error {
	for _, run := range s.eng.Runs() {
		if run.Sha == hex40("A") && run.Outcome == api.OutcomeNone {
			return s.eng.Cancel(run.ID)
		}
	}
	return nil
}

// flushRounds flushes three times, 20 seconds apart: enough for the backoff to reach its slow rate.
func (s *scenario) flushRounds() error {
	for i := 0; i < 3; i++ {
		if _, err := s.eng.Flush(context.Background()); err != nil {
			return err
		}
		s.clock.Advance(20 * time.Second)
	}
	return s.dead()
}

func (s *scenario) runAll() error {
	s.sp.RunAll()
	return s.dead()
}

func (s *scenario) mergeSteps() []func() error {
	first := twoRemotes(sub("A", "f1", "T1"), "origin")
	return []func() error{
		s.submitRun(first), s.cancelA, s.flushRounds, // A's error waits: GitHub does not have the sha
		s.submitRun(first), // a new run of A: its result retires the old error
		s.submitRun(twoRemotes(sub("A", "f1", "T1"), "mirror")),                // merged: the mirror gets a status too
		s.submitRun(sub("X", "f2", "T9")), s.submitRun(sub("X", "main", "T9")), // merged onto the default branch
		s.runAll, s.flushRounds,
	}
}

// checkMerge: every run is done, and on every remote the last status of A and X is exactly one final success.
func (s *scenario) checkMerge(label string) {
	s.t.Helper()
	runs, _, err := s.base.LoadRuns()
	if err != nil {
		s.t.Fatal(err)
	}
	for _, r := range runs {
		if r.State != api.StateDone {
			s.t.Errorf("%s: run %s is %s/%s, want done", label, r.ID, r.State, r.Outcome)
		}
	}
	if es, _ := s.base.ListOutbox(); len(es) != 0 {
		s.t.Errorf("%s: %d outbox files left", label, len(es))
	}
	for _, tag := range []string{"A", "X"} {
		last := map[string]api.OutboxEntry{}
		finals := map[string]int{}
		for _, p := range s.gh.Accepted(hex40(tag)) {
			last[p.Repo] = p
			if p.Final() {
				finals[p.Repo]++
			}
		}
		for repo, p := range last {
			if !p.Final() || p.State != api.PostSuccess || finals[repo] != 1 {
				s.t.Errorf("%s: %s on %s: last post %s %s, %d finals", label, tag, repo, p.Kind, p.State, finals[repo])
			}
		}
		if want := map[string]int{"A": 2, "X": 1}[tag]; len(last) != want {
			s.t.Errorf("%s: %s reached %d remotes, want %d", label, tag, len(last), want)
		}
	}
	if s.gh.Repeats > 1 {
		s.t.Errorf("%s: %d repeated posts", label, s.gh.Repeats)
	}
}

// The third afternoon: Docker goes down while runs wait and comes back. The pause writes statuses (the reason, then the
// place again) and nothing else, so a kill at any of those writes must leave every run ending once with one final post.
func newPauseScenario(t *testing.T, base core.Store) *scenario {
	clk := hubtest.NewClock(epoch)
	w := hubtest.NewWorker().On(hex40("B"), hubtest.NotTested(api.ReasonDocker), hubtest.Pass("b-ok"))
	s := &scenario{t: t, base: base, clock: clk, gh: &hubtest.GitHub{Clock: clk}, worker: w,
		settings: policy.Settings{Cap: 2, Fair: true}, health: hubtest.NewHealth()}
	s.plan, s.verify = s.pauseSteps, s.checkPause
	// The last life: Docker answers, and the hub reads its health as it does while it runs, so the readings that end a
	// pause (a requeued run that finds Docker gone starts one) come in every round.
	s.prepare = func() { s.health.DockerUp() }
	s.round = func() { s.probe(2) }
	return s
}

func (s *scenario) probe(n int) {
	for i := 0; i < n; i++ {
		s.eng.CheckHealth(context.Background())
		s.clock.Advance(10 * time.Second)
	}
}

func (s *scenario) probeStep(n int) func() error {
	return func() error {
		s.probe(n)
		return s.dead()
	}
}

func (s *scenario) dockerDown() error { s.health.DockerDown(); return nil }
func (s *scenario) dockerUp() error   { s.health.DockerUp(); return nil }

func (s *scenario) advance(d time.Duration) func() error {
	return func() error { s.clock.Advance(d); return nil }
}

func (s *scenario) pauseSteps() []func() error {
	return []func() error{
		s.probeStep(1), // the first reading releases the hold
		s.submit("A", "f1", "T1"), s.submit("B", "f2", "T2"), s.submit("C", "f3", "T3"),
		s.dockerDown, s.probeStep(2), // paused: C waits, and says why
		s.submit("D", "f4", "T4"),
		s.advance(core.MinQueuedGap), s.probeStep(1), s.flush,
		s.dockerUp, s.probeStep(2), // resumed
		s.runOne, s.runOne, s.flush, s.runOne, s.runOne, s.flush,
	}
}

// checkPause: every run is done and passed once, with exactly one final post and nothing after it.
func (s *scenario) checkPause(label string) {
	s.t.Helper()
	runs, _, err := s.base.LoadRuns()
	if err != nil {
		s.t.Fatal(err)
	}
	if len(runs) != 4 {
		s.t.Errorf("%s: %d runs, want 4", label, len(runs))
	}
	for _, r := range runs {
		if r.State != api.StateDone || r.Outcome != api.OutcomePass {
			s.t.Errorf("%s: run %s is %s/%s, want done/pass (attempt %d, requeued %v, restarts %d)", label, r.ID, r.State, r.Outcome, r.Attempt, r.Requeued, r.Restarts)
		}
		posts := s.gh.Accepted(r.Sha)
		finals := 0
		for _, p := range posts {
			if p.Final() {
				finals++
			}
		}
		if finals != 1 || !posts[len(posts)-1].Final() {
			s.t.Errorf("%s: run %s has %d final posts, the last post is final: %v", label, r.ID, finals, posts[len(posts)-1].Final())
		}
	}
	if es, _ := s.base.ListOutbox(); len(es) != 0 {
		s.t.Errorf("%s: %d outbox files left after every run is done", label, len(es))
	}
	if s.gh.Repeats > 1 {
		s.t.Errorf("%s: %d repeated posts", label, s.gh.Repeats)
	}
}

func TestKillAtEveryWriteWhileThePauseBeginsAndEnds(t *testing.T) {
	killAtEveryWrite(t, newPauseScenario, 25)
}
