package core_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// A sha pushed to a feature branch and then to the default branch is one run. The run becomes held, so a newer push
// to the feature branch cannot supersede it.
func TestADefaultBranchPushOfAKnownShaMakesTheRunHeld(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.submit(sub("A", "f1", "T1"))
	res, err := r.eng.Submit(sub("A", "main", "T1"))
	if err != nil || !res.Duplicate {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !res.Run.DefaultBranch || res.Run.Class != api.ClassHeld || res.Run.Ref != "refs/heads/main" {
		t.Fatalf("the returned run must show the merge: %+v", res.Run)
	}
	r.submit(sub("B", "f1", "T2"))
	r.settle()
	if a := r.get("A"); a.Outcome != api.OutcomePass || a.State != api.StateDone {
		t.Fatalf("a default-branch run is never superseded: %+v", a)
	}
}

func TestAHeldMergeMovesTheRunToTheFront(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("busy", "x", "0"))
	r.submit(sub("n1", "one", "1"))
	r.submit(sub("n2", "two", "2"))
	r.submit(sub("n2", "main", "2")) // n2 is now on the default branch
	r.settle()
	log := r.worker.Log
	pos := func(tag string) int {
		for i, id := range log {
			if id[len(id)-7:] == hex40(tag)[:7] {
				return i
			}
		}
		return -1
	}
	if !(pos("n2") < pos("n1")) {
		t.Fatalf("n2 must go before n1: %v", log)
	}
}

func twoRemotes(s api.Run, remotes ...string) api.Run {
	s.Repo.GitHub = append(s.Repo.GitHub, api.GitHubRemote{Remote: "mirror", Owner: "acme", Name: "mirror"})
	s.Remotes = remotes
	return s
}

func TestPushingTheShaToASecondRemoteGivesThatRemoteTheStatus(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.submit(twoRemotes(sub("A", "f1", "T1"), "origin"))
	res, err := r.eng.Submit(twoRemotes(sub("A", "f1", "T1"), "mirror"))
	if err != nil || !res.Duplicate {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(res.Run.Remotes) != 2 {
		t.Fatalf("remotes %v", res.Run.Remotes)
	}
	r.settle()
	fin := r.finals("A")
	if len(fin) != 2 || fin[0].Repo == fin[1].Repo {
		t.Fatalf("both remotes need the final status: %+v", fin)
	}
}

func TestARemoteAddedAfterTheOutcomeIsDecidedStillGetsTheFinalStatus(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.gh.Unknown = map[string]bool{hex40("A"): true}
	r.submit(twoRemotes(sub("A", "f1", "T1"), "origin"))
	r.sp.RunAll() // the run is posting; GitHub does not have the sha yet
	if r.get("A").State != api.StatePosting {
		t.Fatalf("%+v", r.get("A"))
	}
	if _, err := r.eng.Submit(twoRemotes(sub("A", "f1", "T1"), "mirror")); err != nil {
		t.Fatal(err)
	}
	r.gh.Land(hex40("A"))
	r.settle()
	if fin := r.finals("A"); len(fin) != 2 {
		t.Fatalf("%+v", fin)
	}
	if r.get("A").State != api.StateDone {
		t.Fatalf("%+v", r.get("A"))
	}
}

// A cancelled run's error post is still waiting for a long retry when the sha is pushed again and passes. The old
// error must never land after the new success.
func TestAnOlderRunsPostNeverLandsAfterANewerRunsResult(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.gh.Unknown = map[string]bool{hex40("A"): true}
	first := r.submit(sub("A", "f1", "T1"))
	if err := r.eng.Cancel(first.ID); err != nil {
		t.Fatal(err)
	}
	r.sp.RunAll()
	for i := 0; i < 4; i++ { // four failed attempts: the next try is five minutes out
		if _, err := r.eng.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(70 * time.Second)
	}
	s := sub("A", "f1", "T1")
	s.Class = api.ClassReuse
	second := r.submit(s)
	if second.ID == first.ID {
		t.Fatal("a cancelled run is not a duplicate")
	}
	r.gh.Land(hex40("A"))
	r.settle()

	posts := r.gh.Accepted(hex40("A"))
	if len(posts) == 0 || posts[len(posts)-1].State != api.PostSuccess {
		t.Fatalf("the last status must be the new success: %+v", posts)
	}
	for _, p := range posts {
		if p.RunID == first.ID {
			t.Fatalf("the old run's post must be dropped: %+v", p)
		}
	}
	if got, _ := r.eng.Get(first.ID); got.State != api.StateDone {
		t.Fatalf("the old run still ends, once: %+v", got)
	}
	r.noErrors()
}

// failSave fails the first write of a run in the posting state.
type failSave struct {
	*hubtest.MemStore
	fail atomic.Bool
}

func (f *failSave) Save(r api.Run) error {
	if f.fail.Load() && r.State == api.StatePosting {
		f.fail.Store(false)
		return errors.New("disk full")
	}
	return f.MemStore.Save(r)
}

func TestAVerdictIsKeptWhenTheRunCannotBeSaved(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	fs := &failSave{MemStore: hubtest.NewMemStore()}
	r.store = fs
	r.restart()
	r.submit(sub("A", "f1", "T1"))
	r.submit(sub("B", "f2", "T2")) // waits for A's slot
	fs.fail.Store(true)
	r.sp.RunNext() // A's worker returns a pass; writing it fails

	if a := r.get("A"); a.State != api.StateRunning {
		t.Fatalf("A is still active: %+v", a)
	}
	if h := r.eng.Health(); h.Active != 1 || h.Queued != 1 {
		t.Fatalf("A holds its slot until the verdict is saved: %+v", h)
	}
	r.clock.Advance(time.Minute)
	r.settle()

	if a := r.get("A"); a.State != api.StateDone || a.Outcome != api.OutcomePass {
		t.Fatalf("%+v", a)
	}
	if fin := r.finals("A"); len(fin) != 1 {
		t.Fatalf("%+v", fin)
	}
	if b := r.get("B"); b.State != api.StateDone {
		t.Fatalf("the slot is freed once A is saved: %+v", b)
	}
	if n := r.worker.CallsFor(hex40("A")); n != 1 {
		t.Fatalf("the verdict was kept, not recomputed: %d runs", n)
	}
}

func TestARetryOfAVerdictWaitsForItsBackoff(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	fs := &failSave{MemStore: hubtest.NewMemStore()}
	r.store = fs
	r.restart()
	r.submit(sub("A", "f1", "T1"))
	fs.fail.Store(true)
	r.sp.RunNext()
	next, err := r.eng.Flush(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := r.clock.Now().Add(time.Second); !next.Equal(want) {
		t.Fatalf("next try at %v, want %v", next, want)
	}
	if r.get("A").State != api.StateRunning {
		t.Fatal("not yet")
	}
	r.clock.Advance(time.Second)
	if _, err := r.eng.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.get("A").State == api.StateRunning {
		t.Fatalf("the saved verdict must have been applied: %+v", r.get("A"))
	}
}

// stubborn is a worker that ignores its context until it is released, like one whose containers take a while to stop.
type stubborn struct{ release chan struct{} }

func (s stubborn) Run(_ context.Context, _ api.Run, v core.View) api.Verdict {
	v.Started()
	<-s.release
	return api.Verdict{Kind: api.VerdictPass}
}

func TestAWorkerThatIsStillStoppingHoldsItsSlot(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	w := stubborn{release: make(chan struct{})}
	r.eng = core.New(core.Options{Store: r.store, Worker: w, Poster: r.gh, Clock: r.clock, Settings: r.set, Spawn: r.sp.Spawn})
	if err := r.eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.submit(sub("A", "f1", "T1"))
	go r.sp.RunNext()
	waitFor(t, func() bool { return r.get("A").State == api.StateRunning })

	r.submit(sub("B", "f1", "T2")) // supersedes A; A's worker has not returned
	if a := r.get("A"); a.Outcome != api.OutcomeSuperseded {
		t.Fatalf("%+v", a)
	}
	if b := r.get("B"); b.State != api.StateQueued || r.sp.Pending() != 0 {
		t.Fatalf("B must wait until A's worker has stopped: %+v pending=%d", b, r.sp.Pending())
	}
	close(w.release)
	waitFor(t, func() bool { return r.sp.Pending() == 1 })
	if b := r.get("B"); b.State != api.StatePreparing {
		t.Fatalf("%+v", b)
	}
}

func TestACancelledReuseRunPostsNoError(t *testing.T) {
	for _, how := range []string{"cancel", "supersede"} {
		r := newRig(t, policy.Settings{Cap: 1})
		r.submit(sub("busy", "x", "0"))
		s := sub("reuse", "f1", "T1")
		s.Class = api.ClassReuse
		run := r.submit(s)
		if how == "cancel" {
			if err := r.eng.Cancel(run.ID); err != nil {
				t.Fatal(err)
			}
		} else {
			r.submit(sub("newer", "f1", "T2"))
		}
		r.settle()
		got := r.get("reuse")
		if got.State != api.StateDone || (got.Outcome != api.OutcomeCancelled && got.Outcome != api.OutcomeSuperseded) {
			t.Fatalf("%s: %+v", how, got)
		}
		if posts := r.gh.Accepted(hex40("reuse")); len(posts) != 0 {
			t.Fatalf("%s: a pass already stands for this tree, so no error may be posted: %+v", how, posts)
		}
	}
}

func TestARunGivesUpAfterThreeRequeues(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.worker.On(hex40("a"), hubtest.NotTested("r1"), hubtest.NotTested("r2"), hubtest.NotTested("r3"), hubtest.NotTested("r4"))
	r.submit(sub("a", "feat", "1"))
	r.settle()
	got := r.get("a")
	if got.Outcome != api.OutcomeNotTested || got.Attempt != 3 || r.worker.CallsFor(hex40("a")) != 4 {
		t.Fatalf("%+v calls=%d", got, r.worker.CallsFor(hex40("a")))
	}
	if fin := r.finals("a"); len(fin) != 1 || fin[0].Text != "not tested: gave up after 3 attempts" {
		t.Fatalf("%+v", fin)
	}
}
