package core_test

import (
	"context"
	"fmt"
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
	if got := r.texts("s2"); len(got) != 1 || got[0] != "queued #1 · ~10m" {
		t.Errorf("s2 was told %q, want queued #1 with the wait: no heavy job ahead, 2m of light work overlaps, then 8m", got)
	}
	if got := r.texts("s3"); len(got) != 1 || got[0] != "queued #2 · ~16m" {
		t.Errorf("s3 was told %q, want queued #2 with 8m ahead and its own 8m", got)
	}
	// The first run ends: s2 starts, and s3's place and wait change, so it is told again, once.
	r.sp.RunNext()
	r.deliver()
	got := r.texts("s3")
	if len(got) != 2 || got[1] != "queued #1 · ~10m" {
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
	if first.ETAMs != (16*time.Minute).Milliseconds() || !first.ETAAt.Equal(epoch.Add(2*time.Second)) {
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

// However often the line moves, a run makes at most MaxProgressPosts pending posts and its final status still goes.
func TestProgressPostsAreBounded(t *testing.T) {
	r := fairRig(t, 1, nil)
	r.submit(branchSub("s0")) // takes the only slot
	var runs []api.Run
	for i := 1; i <= core.MaxProgressPosts+10; i++ {
		runs = append(runs, r.submit(branchSub(fmt.Sprintf("q%02d", i))))
	}
	last := fmt.Sprintf("q%02d", core.MaxProgressPosts+10)
	r.deliver()
	for _, q := range runs[:len(runs)-1] { // every run ahead of the last leaves the line, and the last moves up
		if err := r.eng.Cancel(q.ID); err != nil {
			t.Fatal(err)
		}
		r.deliver()
	}
	pend := 0
	for _, e := range r.gh.Accepted(hex40(last)) {
		if !e.Final() {
			pend++
		}
	}
	if pend == 0 || pend > core.MaxProgressPosts {
		t.Errorf("%d pending posts for one run, the limit is %d", pend, core.MaxProgressPosts)
	}
	r.settle()
	if f := r.finals(last); len(f) != 1 {
		t.Errorf("%d final posts for the run that hit the limit", len(f))
	}
	r.noErrors()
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

func TestQueueShowsPlacesAndWaits(t *testing.T) {
	r := fairRig(t, 1, alphaHistory)
	r.submit(branchSub("s1"))
	r.submit(branchSub("s2"))
	r.submit(branchSub("s3"))
	queued, place, wait := r.eng.Queue()
	if len(queued) != 2 || queued[0].Sha != hex40("s2") || place[queued[0].ID] != 1 || place[queued[1].ID] != 2 {
		t.Errorf("queued %v places %v", queued, place)
	}
	if wait[queued[0].ID] != 10*time.Minute || wait[queued[1].ID] != 16*time.Minute {
		t.Errorf("waits %v", wait)
	}
	if p := r.eng.Place(queued[1].ID); p != 2 {
		t.Errorf("place %d", p)
	}
}
