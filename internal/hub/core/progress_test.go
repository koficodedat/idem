package core_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
	"github.com/koficodedat/idem/internal/metrics"
)

// alphaHistory has five passed runs of a 2 minute light job and an 8 minute heavy job for repo alpha.
func alphaHistory() policy.History {
	var ls []metrics.Line
	for i := 0; i < 5; i++ {
		at := epoch.Add(-time.Duration(i+1) * time.Hour)
		run := fmt.Sprintf("old%d", i)
		ls = append(ls,
			metrics.Line{V: 1, At: at, Kind: metrics.KindJob, Repo: "alpha", Run: run, Job: "unit", Lane: "light", Outcome: "pass", DurMs: 2 * 60 * 1000},
			metrics.Line{V: 1, At: at, Kind: metrics.KindJob, Repo: "alpha", Run: run, Job: "e2e", Lane: "heavy", Outcome: "pass", DurMs: 8 * 60 * 1000})
	}
	return policy.NewHistory(ls)
}

func fairRig(t *testing.T, cap int, hist func() policy.History) *rig {
	t.Helper()
	r := newRig(t, policy.Settings{Cap: cap, Fair: true})
	r.hist = hist
	r.restart()
	return r
}

// texts is what GitHub was told about a sha while the run was not final, in order.
func (r *rig) texts(sha string) []string {
	var out []string
	for _, e := range r.gh.Accepted(hex40(sha)) {
		if !e.Final() {
			out = append(out, e.Text)
		}
	}
	return out
}

func (r *rig) deliver() {
	r.t.Helper()
	if _, err := r.eng.Flush(context.Background()); err != nil {
		r.t.Fatal(err)
	}
}

// branchSub is a submission on its own branch and tree, so no run supersedes or attaches to another.
func branchSub(tag string) api.Run { return sub(tag, "br-"+tag, tag) }

func TestQueuedStatusShowsPlaceAndExpectedWait(t *testing.T) {
	r := fairRig(t, 1, alphaHistory)
	r.submit(branchSub("s1"))
	r.submit(branchSub("s2"))
	r.submit(branchSub("s3"))
	r.deliver()
	// The only slot is taken by s1, which has not started its 2m of light jobs and then its 8m heavy job: s2 starts when
	// s1 is done, 10m from now, and needs its own 2m and 8m. s3 starts when s2 is done.
	if got := r.texts("s2"); len(got) != 1 || got[0] != "queued #1 · ~20m" {
		t.Errorf("s2 was told %q, want queued #1 with 10m for the slot and its own 10m", got)
	}
	if got := r.texts("s3"); len(got) != 1 || got[0] != "queued #2 · ~30m" {
		t.Errorf("s3 was told %q, want queued #2 with 20m for the slot and its own 10m", got)
	}
	// The first run ends: s2 starts, and s3's place and wait change, so it is told again, once.
	r.clock.Advance(core.MinQueuedGap)
	r.sp.RunNext()
	r.deliver()
	got := r.texts("s3")
	if len(got) != 2 || got[1] != "queued #1 · ~20m" {
		t.Errorf("s3 was told %q after the line moved", got)
	}
	r.noErrors()
}

func TestTheExpectedWaitFirstShownIsKeptOnTheRun(t *testing.T) {
	r := fairRig(t, 1, alphaHistory)
	r.submit(branchSub("s1"))
	r.submit(branchSub("s2"))
	r.submit(branchSub("s3"))
	first := r.get("s3")
	if first.ETAMs != (30*time.Minute).Milliseconds() || !first.ETAAt.Equal(epoch.Add(2*time.Second)) {
		t.Errorf("s3 recorded eta %d at %v", first.ETAMs, first.ETAAt)
	}
	r.sp.RunNext() // the line moves and the figure shown changes
	if now := r.get("s3"); now.ETAMs != first.ETAMs || !now.ETAAt.Equal(first.ETAAt) {
		t.Errorf("the figure first shown changed: %d at %v", now.ETAMs, now.ETAAt)
	}
	runs, _, err := r.store.LoadRuns()
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if run.Sha == hex40("s3") && run.ETAMs != first.ETAMs {
			t.Errorf("not on disk: %d", run.ETAMs)
		}
	}
}

func TestWaitUnknownWithoutHistory(t *testing.T) {
	r := fairRig(t, 1, nil)
	r.submit(branchSub("s1"))
	r.submit(branchSub("s2"))
	r.deliver()
	if got := r.texts("s2"); len(got) != 1 || got[0] != "queued #1" {
		t.Errorf("told %q, want a place and no wait", got)
	}
	if r.get("s2").ETAMs != 0 {
		t.Error("a wait was recorded that was never shown")
	}
}

// policy: fifo posts what slice 1 posted: one queued line with the place, no wait, no later changes.
func TestFIFOPolicyPostsAsSlice1(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.hist = alphaHistory
	r.restart()
	r.submit(branchSub("s1"))
	r.submit(branchSub("s2"))
	r.submit(branchSub("s3"))
	r.deliver()
	r.sp.RunNext()
	r.deliver()
	if got := r.texts("s3"); len(got) != 1 || got[0] != "queued #2" {
		t.Errorf("fifo told %q", got)
	}
	if r.get("s3").ETAMs != 0 {
		t.Error("fifo recorded a wait")
	}
}

// The pending status follows the run: it says "running", then each job that starts, and says nothing when nothing is
// new. The poster delivers between the steps here, so every text is seen.
func TestEveryJobStartIsTold(t *testing.T) {
	r := fairRig(t, 1, nil)
	steps := make(chan struct{})
	resume := make(chan struct{})
	r.custom = &pacedWorker{steps: steps, resume: resume}
	r.restart()
	run := r.submit(branchSub("s1"))
	_ = run
	done := make(chan struct{})
	go func() { r.sp.RunAll(); close(done) }()
	for _, want := range []string{"running", "running 0/3 · unit", "running 1/3 · e2e"} {
		<-steps
		r.deliver()
		got := r.texts("s1")
		if len(got) == 0 || got[len(got)-1] != want {
			t.Fatalf("after the step: told %q, want the last to be %q", got, want)
		}
		resume <- struct{}{}
	}
	<-done
	r.noErrors()
}

// pacedWorker reports a job start, then waits for the test to deliver the post and let it go on.
type pacedWorker struct {
	steps  chan struct{}
	resume chan struct{}
}

func (w *pacedWorker) Run(_ context.Context, _ api.Run, v core.View) api.Verdict {
	s := v.(core.Staged)
	v.Started()
	w.steps <- struct{}{}
	<-w.resume
	s.Stage(0, 3, "unit")
	w.steps <- struct{}{}
	<-w.resume
	s.Stage(0, 3, "unit") // nothing new
	s.Stage(1, 3, "e2e")
	w.steps <- struct{}{}
	<-w.resume
	return api.Verdict{Kind: api.VerdictPass}
}

// moveUpTo submits a hold-up run s0 that takes the only slot and then n queued runs, delivers, and cancels every queued
// run but the last, a rate-limit gap apart, so the last one moves up the line n-1 times. It returns the last run's tag.
func moveUpTo(t *testing.T, r *rig, n int) string {
	t.Helper()
	r.submit(branchSub("s0"))
	var runs []api.Run
	for i := 1; i <= n; i++ {
		runs = append(runs, r.submit(branchSub(fmt.Sprintf("q%02d", i))))
	}
	r.deliver()
	for _, q := range runs[:len(runs)-1] {
		r.clock.Advance(core.MinQueuedGap)
		if err := r.eng.Cancel(q.ID); err != nil {
			t.Fatal(err)
		}
		r.deliver()
	}
	return fmt.Sprintf("q%02d", n)
}

// However often the line moves, a run makes at most MaxQueuedPosts queued posts and its final status still goes.
func TestQueuedPostsAreBounded(t *testing.T) {
	r := fairRig(t, 1, nil)
	last := moveUpTo(t, r, core.MaxQueuedPosts+10)
	pend := len(r.texts(last))
	if pend != core.MaxQueuedPosts {
		t.Errorf("%d queued posts for one run, want the limit %d", pend, core.MaxQueuedPosts)
	}
	r.settle()
	if f := r.finals(last); len(f) != 1 {
		t.Errorf("%d final posts for the run that hit the limit", len(f))
	}
	r.noErrors()
}

// A run whose line moved until its queued posts ran out is still told that it runs: the first post of each kind goes
// through whatever the cap on the kinds before it.
func TestRunningIsTold(t *testing.T) {
	r := fairRig(t, 1, nil)
	r.custom = &stagingWorker{r: r} // tells "running" and ends
	r.restart()
	last := moveUpTo(t, r, core.MaxQueuedPosts+3)
	s0 := r.get("s0")
	if err := r.eng.Cancel(s0.ID); err != nil { // the slot is free: the last run starts and ends
		t.Fatal(err)
	}
	r.settle()
	got := r.texts(last)
	if len(got) == 0 || got[len(got)-1] != "running" {
		t.Errorf("told %q, want the last to be %q although the queued posts hit the cap", got, "running")
	}
	r.noErrors()
}

// A place that changes again within MinQueuedGap is not told; the next change after the gap is.
func TestQueuedPostsAreRateLimited(t *testing.T) {
	r := fairRig(t, 1, nil)
	r.submit(branchSub("s0"))
	q1 := r.submit(branchSub("q1"))
	q2 := r.submit(branchSub("q2"))
	r.submit(branchSub("q3"))
	r.deliver()
	if err := r.eng.Cancel(q1.ID); err != nil { // q3 moves from #3 to #2 a second after it was told #3
		t.Fatal(err)
	}
	r.deliver()
	if got := r.texts("q3"); len(got) != 1 || got[0] != "queued #3" {
		t.Errorf("told %q, want only the first place: the change came too soon", got)
	}
	r.clock.Advance(core.MinQueuedGap)
	if err := r.eng.Cancel(q2.ID); err != nil {
		t.Fatal(err)
	}
	r.deliver()
	if got := r.texts("q3"); len(got) != 2 || got[1] != "queued #1" {
		t.Errorf("told %q, want the new place once the gap had passed", got)
	}
	r.noErrors()
}

// stagingWorker reports n job starts and delivers the posts after each, so none is replaced before it is sent.
type stagingWorker struct {
	r *rig
	n int
}

func (w *stagingWorker) Run(_ context.Context, _ api.Run, v core.View) api.Verdict {
	s := v.(core.Staged)
	v.Started()
	w.r.deliver()
	for i := 0; i < w.n; i++ {
		s.Stage(i, w.n, fmt.Sprintf("job%02d", i))
		w.r.deliver()
	}
	return api.Verdict{Kind: api.VerdictPass}
}

// Each job start is news and is told at once, but a run makes at most MaxRunningPosts of them.
func TestJobStartsAreBoundedButNotRateLimited(t *testing.T) {
	r := fairRig(t, 1, nil)
	r.custom = &stagingWorker{r: r, n: core.MaxRunningPosts + 8}
	r.restart()
	r.submit(branchSub("s1"))
	r.settle()
	var running []string
	for _, x := range r.texts("s1") {
		if len(x) >= 7 && x[:7] == "running" {
			running = append(running, x)
		}
	}
	if len(running) != core.MaxRunningPosts {
		t.Errorf("%d running posts %q, want %d in the same second", len(running), running, core.MaxRunningPosts)
	}
	r.noErrors()
}

// countingStore counts reads of the outbox.
type countingStore struct {
	core.Store
	mu    sync.Mutex
	lists int
}

func (s *countingStore) ListOutbox() ([]api.OutboxEntry, error) {
	s.mu.Lock()
	s.lists++
	s.mu.Unlock()
	return s.Store.ListOutbox()
}

func (s *countingStore) reads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lists
}

// Waiting runs whose place did not change cost nothing: an event reads the outbox for the runs it posts for, not for
// every run in line.
func TestAnEventDoesNotReadTheOutboxForEveryWaitingRun(t *testing.T) {
	cs := &countingStore{Store: hubtest.NewMemStore()}
	r := fairRig(t, 1, alphaHistory)
	r.store = cs
	r.restart()
	r.submit(branchSub("s0"))
	var runs []api.Run
	for i := 0; i < 30; i++ {
		runs = append(runs, r.submit(branchSub(fmt.Sprintf("q%02d", i))))
	}
	r.deliver()
	before := cs.reads()
	// The last run in line leaves: no other run's place or wait changes.
	if err := r.eng.Cancel(runs[len(runs)-1].ID); err != nil {
		t.Fatal(err)
	}
	if n := cs.reads() - before; n > 3 {
		t.Errorf("one cancel read the outbox %d times with 29 runs waiting", n)
	}
	// The first run leaves: every place moves, but only inside the rate limit, so nothing is posted and nothing is read
	// per run.
	before = cs.reads()
	if err := r.eng.Cancel(runs[0].ID); err != nil {
		t.Fatal(err)
	}
	if n := cs.reads() - before; n > 3 {
		t.Errorf("a cancel that moved the line read the outbox %d times", n)
	}
	r.noErrors()
}

// failingPosts refuses to write an outbox entry of the runs in fail.
type failingPosts struct {
	core.Store
	mu   sync.Mutex
	fail map[string]bool
	all  bool // every entry
}

func (s *failingPosts) PutOutbox(e api.OutboxEntry) error {
	s.mu.Lock()
	bad := s.fail[e.RunID] || s.all
	s.mu.Unlock()
	if bad {
		return fmt.Errorf("disk full for %s", e.RunID)
	}
	return s.Store.PutOutbox(e)
}

// A status that cannot be written for another run is logged; it does not fail the Cancel of the run ahead of it.
func TestAFailedPostForAnotherRunDoesNotFailACancel(t *testing.T) {
	fp := &failingPosts{Store: hubtest.NewMemStore(), fail: map[string]bool{}}
	r := fairRig(t, 1, nil)
	r.store = fp
	r.restart()
	r.submit(branchSub("s0"))
	q1 := r.submit(branchSub("q1"))
	q2 := r.submit(branchSub("q2"))
	r.deliver()
	fp.mu.Lock()
	fp.fail[q2.ID] = true
	fp.mu.Unlock()
	r.clock.Advance(core.MinQueuedGap)
	if err := r.eng.Cancel(q1.ID); err != nil { // q2 moves up; its new status cannot be written
		t.Errorf("Cancel failed for another run's post: %v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.errs) == 0 {
		t.Error("the failed post was not reported")
	}
	r.errs = nil
}

// A run's own first status that cannot be written does fail its Submit: the caller must know it was not told.
func TestAFailedPostForTheSubmittedRunFailsSubmit(t *testing.T) {
	fp := &failingPosts{Store: hubtest.NewMemStore(), fail: map[string]bool{}}
	r := fairRig(t, 1, nil)
	r.store = fp
	r.restart()
	r.submit(branchSub("s0"))
	fp.mu.Lock()
	fp.all = true
	fp.mu.Unlock()
	if _, err := r.eng.Submit(branchSub("q1")); err == nil {
		t.Error("Submit said all was well although the run's queued status was not written")
	}
	r.mu.Lock()
	r.errs = nil
	r.mu.Unlock()
}

// A restart does not repeat what was already said.
func TestRestartDoesNotRepostTheSameLine(t *testing.T) {
	r := fairRig(t, 1, alphaHistory)
	r.submit(branchSub("s1"))
	r.submit(branchSub("s2"))
	r.deliver()
	before := len(r.gh.Accepted(hex40("s2")))
	r.restart()
	r.deliver()
	if after := len(r.gh.Accepted(hex40("s2"))); after != before {
		t.Errorf("a restart posted %d more", after-before)
	}
}

func TestOnEndedIsCalledOncePerRun(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1, Fair: true})
	var got []api.Run
	r.ended = func(run api.Run) { got = append(got, run) }
	r.worker.On(hex40("s1"), hubtest.NotTested("docker-down"), hubtest.Pass("")) // requeued once: one end, not two
	r.restart()
	r.submit(branchSub("s1"))
	r.submit(branchSub("s2"))
	r.settle()
	if len(got) != 2 {
		t.Fatalf("OnEnded was called %d times, want 2", len(got))
	}
	for _, run := range got {
		if run.Outcome == api.OutcomeNone || run.Ended.IsZero() {
			t.Errorf("run %s ended without an outcome: %+v", run.ID, run)
		}
	}
}

// With scheduler: off no heavy job takes a turn or a ticket, so there is no lane to wait for: no place, no wait.
func TestSchedulerOffShowsNoPlaceOrWait(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1, Fair: true, NoGate: true})
	r.hist = alphaHistory
	r.restart()
	r.submit(branchSub("s1"))
	r.submit(branchSub("s2"))
	r.submit(branchSub("s3"))
	r.deliver()
	for _, sha := range []string{"s2", "s3"} {
		if got := r.texts(sha); len(got) != 1 || got[0] != "queued" {
			t.Errorf("%s was told %q, want a plain queued", sha, got)
		}
		if r.get(sha).ETAMs != 0 {
			t.Errorf("%s recorded a wait that was never shown", sha)
		}
	}
	queued, place, wait := r.eng.Queue()
	if len(queued) != 2 || len(place) != 0 || len(wait) != 0 {
		t.Errorf("queue %d runs, places %v, waits %v; want the runs in order and no places or waits", len(queued), place, wait)
	}
	if p := r.eng.Place(queued[0].ID); p != 0 {
		t.Errorf("place %d", p)
	}
	r.noErrors()
}

func TestQueueShowsPlacesAndWaits(t *testing.T) {
	r := fairRig(t, 1, alphaHistory)
	r.submit(branchSub("s1"))
	r.submit(branchSub("s2"))
	r.submit(branchSub("s3"))
	queued, place, wait := r.eng.Queue()
	if len(queued) != 2 || queued[0].Sha != hex40("s2") || place[queued[0].ID] != 1 || place[queued[1].ID] != 2 {
		t.Errorf("queued %v places %v", queued, place)
	}
	if wait[queued[0].ID] != 20*time.Minute || wait[queued[1].ID] != 30*time.Minute {
		t.Errorf("waits %v", wait)
	}
	if p := r.eng.Place(queued[1].ID); p != 2 {
		t.Errorf("place %d", p)
	}
}
