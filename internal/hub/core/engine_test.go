package core_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
)

func TestAPassingRunEndsOnceWithOneFinalPost(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.worker.On(hex40("a"), hubtest.Pass("img=x 5s"))
	run := r.submit(sub("a", "feat", "1"))
	if run.State != api.StatePreparing {
		t.Fatalf("a free slot dispatches at once: %s", run.State)
	}
	if !strings.HasPrefix(run.ID, "r-20261208-140000-") || run.Proto != api.Proto || run.Submitted.IsZero() {
		t.Fatalf("%+v", run)
	}
	r.settle()

	got := r.get("a")
	if got.State != api.StateDone || got.Outcome != api.OutcomePass || got.Started.IsZero() || got.Ended.IsZero() {
		t.Fatalf("%+v", got)
	}
	fin := r.finals("a")
	if len(fin) != 1 || fin[0].State != api.PostSuccess || fin[0].Text != "img=x 5s" || fin[0].Owner != "acme" || fin[0].Repo != "alpha" {
		t.Fatalf("finals %+v", fin)
	}
	acc := r.gh.Accepted(hex40("a"))
	if !acc[len(acc)-1].Final() {
		t.Fatalf("the final post must be last: %+v", acc)
	}
	r.noErrors()
}

func TestTheEventLogShowsEveryStep(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	run := r.submit(sub("a", "feat", "1"))
	r.settle()
	evs, err := r.store.Events(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, e := range evs {
		if e.Kind == api.EventState {
			seq = append(seq, string(e.State))
		}
	}
	if got := strings.Join(seq, ">"); got != "queued>preparing>running>posting>done" {
		t.Fatalf("states %q", got)
	}
}

func TestAWaitingRunPostsQueuedWithItsPlace(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("a", "one", "1"))
	r.submit(sub("b", "two", "2"))
	if _, err := r.eng.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	acc := r.gh.Accepted(hex40("b"))
	if len(acc) != 1 || acc[0].Kind != api.PostQueued || acc[0].State != api.PostPending || acc[0].Text != "queued #1" {
		t.Fatalf("%+v", acc)
	}
	if len(r.gh.Accepted(hex40("a"))) != 0 {
		t.Fatal("a run that started at once has nothing queued to post")
	}
	r.settle()
	if r.get("a").State != api.StateDone || r.get("b").State != api.StateDone {
		t.Fatal("both must finish")
	}
}

func TestReuseRunsPostNoPending(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("a", "one", "1"))
	s := sub("b", "two", "2")
	s.Class = api.ClassReuse
	r.submit(s)
	r.settle()
	for _, e := range r.gh.Accepted(hex40("b")) {
		if !e.Final() {
			t.Fatalf("a reuse run posts only its result: %+v", e)
		}
	}
}

func TestSubmittingTheSameShaTwiceGivesOneRun(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	first := r.submit(sub("a", "feat", "1"))
	res, err := r.eng.Submit(sub("a", "feat", "1"))
	if err != nil || !res.Duplicate || res.Run.ID != first.ID {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(r.eng.Runs()) != 1 {
		t.Fatalf("%d runs", len(r.eng.Runs()))
	}
}

func TestANewPushDropsAWaitingRun(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("busy", "other", "0")) // holds the only slot
	r.submit(sub("old", "feat", "1"))
	r.submit(sub("new", "feat", "2"))
	r.settle()

	old := r.get("old")
	if old.Outcome != api.OutcomeSuperseded || old.State != api.StateDone || old.SupersededBy != hex40("new") {
		t.Fatalf("%+v", old)
	}
	if n := r.worker.CallsFor(hex40("old")); n != 0 {
		t.Fatalf("a dropped run never starts a job (%d calls)", n)
	}
	fin := r.finals("old")
	if len(fin) != 1 || fin[0].State != api.PostError || fin[0].Text != "cancelled: superseded by "+hex40("new")[:7] {
		t.Fatalf("%+v", fin)
	}
	if r.get("new").Outcome != api.OutcomePass {
		t.Fatalf("new: %+v", r.get("new"))
	}
}

func TestANewPushInterruptsARunningRun(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	hold := make(chan struct{})
	r.worker.On(hex40("old"), hubtest.Step{Hold: hold, Verdict: api.Verdict{Kind: api.VerdictPass, Detail: "too late"}})
	r.submit(sub("old", "feat", "1"))

	finished := make(chan struct{})
	go func() { r.sp.RunNext(); close(finished) }() // the worker of "old" blocks until it is cancelled
	waitFor(t, func() bool { return r.get("old").State == api.StateRunning })

	r.submit(sub("new", "feat", "2")) // cancels old's context
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker was not told to stop")
	}
	old := r.get("old")
	if old.Outcome != api.OutcomeSuperseded || old.State != api.StatePosting {
		t.Fatalf("%+v", old)
	}
	r.settle()
	if fin := r.finals("old"); len(fin) != 1 || fin[0].State != api.PostError {
		t.Fatalf("the stopped worker's verdict must not post: %+v", fin)
	}
	r.noErrors()
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestKeepRunningLetsARunningRunFinish(t *testing.T) {
	r := newRig(t, policy.Settings{KeepRunning: true})
	r.submit(sub("old", "feat", "1"))
	r.submit(sub("new", "feat", "2"))
	r.settle()
	if got := r.get("old"); got.Outcome != api.OutcomePass {
		t.Fatalf("%+v", got)
	}
}

func TestNotTestedRequeuesOnceThenEndsInAnError(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.worker.On(hex40("a"), hubtest.NotTested("timeout"), hubtest.NotTested("timeout"))
	r.submit(sub("a", "feat", "1"))
	r.settle()

	got := r.get("a")
	if got.Outcome != api.OutcomeNotTested || got.Attempt != 1 || r.worker.CallsFor(hex40("a")) != 2 {
		t.Fatalf("%+v calls=%d", got, r.worker.CallsFor(hex40("a")))
	}
	fin := r.finals("a")
	if len(fin) != 1 || fin[0].State != api.PostError || fin[0].Text != "not tested: timeout" {
		t.Fatalf("%+v", fin)
	}
}

func TestNotTestedThenPassIsAPass(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.worker.On(hex40("a"), hubtest.NotTested("docker-down"), hubtest.Pass("ok"))
	r.submit(sub("a", "feat", "1"))
	r.settle()
	if got := r.get("a"); got.Outcome != api.OutcomePass || got.Attempt != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestAFailureAndAnErrorMapToStatusStates(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.worker.On(hex40("f"), hubtest.Fail("failed: e2e,audit"))
	r.worker.On(hex40("e"), hubtest.Error("bump the image"))
	r.submit(sub("f", "one", "1"))
	r.submit(sub("e", "two", "2"))
	r.settle()
	if fin := r.finals("f"); len(fin) != 1 || fin[0].State != api.PostFailure || fin[0].Text != "failed: e2e,audit" {
		t.Fatalf("%+v", fin)
	}
	if fin := r.finals("e"); len(fin) != 1 || fin[0].State != api.PostError || fin[0].Text != "not tested: bump the image" {
		t.Fatalf("%+v", fin)
	}
}

func TestTheSameTreeAttachesAndBothShasGetTheResult(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.worker.On(hex40("a"), hubtest.Pass("img=x 9s"))
	r.submit(sub("a", "feat", "same"))
	r.submit(sub("b", "feat", "same")) // an amended commit with the same tree
	if r.get("b").AttachedTo != r.get("a").ID {
		t.Fatalf("b: %+v", r.get("b"))
	}
	r.settle()
	if r.worker.CallsFor(hex40("a")) != 1 || r.worker.CallsFor(hex40("b")) != 0 {
		t.Fatal("only the host runs jobs")
	}
	for _, tag := range []string{"a", "b"} {
		got := r.get(tag)
		fin := r.finals(tag)
		if got.State != api.StateDone || got.Outcome != api.OutcomePass || len(fin) != 1 || fin[0].Text != "img=x 9s" {
			t.Errorf("%s: run=%+v finals=%+v", tag, got, fin)
		}
	}
}

func TestTheDefaultBranchGoesFirstAndIsNeverDropped(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("busy", "x", "0"))
	r.submit(sub("n1", "one", "1"))
	r.submit(sub("m1", "main", "2"))
	r.submit(sub("m2", "main", "3"))
	r.settle()
	order := r.worker.Log
	if len(order) != 4 {
		t.Fatalf("worker log %v", order)
	}
	pos := func(tag string) int {
		for i, id := range order {
			if strings.HasSuffix(id, hex40(tag)[:7]) {
				return i
			}
		}
		return -1
	}
	if !(pos("m1") < pos("n1") && pos("m2") < pos("n1")) {
		t.Fatalf("held runs go before normal ones: %v", order)
	}
	for _, tag := range []string{"m1", "m2"} {
		if r.get(tag).Outcome != api.OutcomePass {
			t.Errorf("%s: %+v", tag, r.get(tag))
		}
	}
}

func TestAtMostCapRunsAreActive(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 2})
	for i, tag := range []string{"a", "b", "c", "d"} {
		r.submit(sub(tag, "b"+tag, string(rune('1'+i))))
	}
	if r.sp.Pending() != 2 {
		t.Fatalf("%d workers started, cap 2", r.sp.Pending())
	}
	r.sp.RunNext()
	if r.sp.Pending() != 2 {
		t.Fatalf("a finished run frees a slot: %d pending", r.sp.Pending())
	}
	r.settle()
	h := r.eng.Health()
	if h.Active != 0 || h.Queued != 0 || h.Posting != 0 || h.Outbox != 0 {
		t.Fatalf("%+v", h)
	}
}

func TestOwnerCancel(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("busy", "x", "0"))
	run := r.submit(sub("a", "feat", "1"))
	if err := r.eng.Cancel(run.ID); err != nil {
		t.Fatal(err)
	}
	r.settle()
	if got := r.get("a"); got.Outcome != api.OutcomeCancelled || got.State != api.StateDone {
		t.Fatalf("%+v", got)
	}
	if fin := r.finals("a"); len(fin) != 1 || fin[0].Text != "cancelled: by the owner" || fin[0].State != api.PostError {
		t.Fatalf("%+v", fin)
	}
	if err := r.eng.Cancel("r-nope"); !errors.Is(err, core.ErrUnknownRun) {
		t.Fatalf("want ErrUnknownRun, got %v", err)
	}
	if err := r.eng.Cancel(run.ID); err != nil {
		t.Fatalf("cancelling twice is not an error: %v", err)
	}
}

func TestBranchDeleted(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("busy", "x", "0"))
	r.submit(sub("a", "feat", "1"))
	if err := r.eng.BranchDeleted("/w/alpha/.git", "refs/heads/feat"); err != nil {
		t.Fatal(err)
	}
	r.settle()
	if got := r.get("a"); got.Outcome != api.OutcomeCancelled || r.finals("a")[0].Text != "cancelled: branch deleted" {
		t.Fatalf("%+v", got)
	}
}

func TestARunWithoutAGitHubRemoteHasNothingToPost(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	s := sub("a", "feat", "1")
	s.Remotes = nil
	r.submit(s)
	r.settle()
	if got := r.get("a"); got.State != api.StateDone || got.Outcome != api.OutcomePass {
		t.Fatalf("%+v", got)
	}
	if r.gh.CallCount() != 0 {
		t.Fatal("no remote, no post")
	}
}

func TestEveryPushedGitHubRemoteGetsTheStatus(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	s := sub("a", "feat", "1")
	s.Repo.GitHub = append(s.Repo.GitHub,
		api.GitHubRemote{Remote: "mirror", Owner: "acme", Name: "alpha-mirror"},
		api.GitHubRemote{Remote: "unpushed", Owner: "acme", Name: "alpha-other"})
	s.Remotes = []string{"origin", "mirror"}
	r.gh.Script = []int{201, 503} // the mirror is down for a moment
	r.submit(s)
	r.sp.RunAll()
	if _, err := r.eng.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.get("a").State != api.StatePosting {
		t.Fatal("the run is done only when every final post is delivered")
	}
	r.settle()
	fin := r.finals("a")
	if len(fin) != 2 || fin[0].Repo == fin[1].Repo {
		t.Fatalf("%+v", fin)
	}
	if r.get("a").State != api.StateDone {
		t.Fatalf("%+v", r.get("a"))
	}
}

func TestAWorkerPanicIsAnError(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.eng = core.New(core.Options{Store: r.store, Worker: panicWorker{}, Poster: r.gh, Clock: r.clock, Spawn: r.sp.Spawn})
	if err := r.eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.submit(sub("a", "feat", "1"))
	r.settle()
	if got := r.get("a"); got.Outcome != api.OutcomeError || !strings.Contains(got.Detail, "worker panicked") {
		t.Fatalf("%+v", got)
	}
}

type panicWorker struct{}

func (panicWorker) Run(context.Context, api.Run, core.View) api.Verdict { panic("boom") }

func TestHealthCountsStates(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("a", "one", "1"))
	r.submit(sub("b", "two", "2"))
	h := r.eng.Health()
	if h.Proto != api.Proto || h.Active != 1 || h.Queued != 1 {
		t.Fatalf("%+v", h)
	}
}

func TestServeDeliversPostsAsTheClockMoves(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.gh.Unknown = map[string]bool{hex40("a"): true}
	r.submit(sub("a", "feat", "1"))
	r.sp.RunAll()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.eng.Serve(ctx) }()
	waitFor(t, func() bool { return r.gh.CallCount() >= 1 }) // first try: 422
	r.gh.Land(hex40("a"))                                    // the push lands
	if err := r.eng.Nudge(hex40("a")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return r.get("a").State == api.StateDone })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve returned %v", err)
	}
}
