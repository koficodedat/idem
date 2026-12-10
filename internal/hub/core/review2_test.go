package core_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// failPrep fails the next write of a run that moves to preparing, once armed. That is the dispatch write.
type failPrep struct {
	*hubtest.MemStore
	arm atomic.Bool
}

func (f *failPrep) Save(r api.Run) error {
	if f.arm.Load() && r.State == api.StatePreparing {
		f.arm.Store(false)
		return errors.New("disk hiccup")
	}
	return f.MemStore.Save(r)
}

// Attempt 1 is not tested and requeued, but the write that dispatches attempt 2 fails. Attempt 1's verdict was used up.
// It must not be held and applied to attempt 2 later.
func TestAVerdictThatWasAppliedIsNotHeldAgainstTheNextAttempt(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	fs := &failPrep{MemStore: hubtest.NewMemStore()}
	r.store = fs
	r.restart()
	r.worker.On(hex40("A"), hubtest.NotTested("timeout"), hubtest.Pass("ok"))
	r.submit(sub("A", "f1", "T1"))
	fs.arm.Store(true)
	r.sp.RunNext() // attempt 1: not tested; the requeue is saved, the dispatch is not
	if a := r.get("A"); a.State != api.StateQueued || a.Attempt != 1 {
		t.Fatalf("%+v", a)
	}
	r.submit(sub("C", "f2", "T2")) // any event dispatches A again: attempt 2
	r.clock.Advance(2 * time.Second)
	if _, err := r.eng.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.settle()
	if a := r.get("A"); a.Outcome != api.OutcomePass || r.worker.CallsFor(hex40("A")) != 2 {
		t.Fatalf("attempt 2 was ended by attempt 1's verdict: %+v (calls %d)", a, r.worker.CallsFor(hex40("A")))
	}
}

// With no other event, the failed dispatch is tried again from Flush.
func TestADispatchThatCouldNotBeSavedIsRetried(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	fs := &failPrep{MemStore: hubtest.NewMemStore()}
	r.store = fs
	r.restart()
	r.worker.On(hex40("A"), hubtest.NotTested("timeout"), hubtest.Pass("ok"))
	r.submit(sub("A", "f1", "T1"))
	fs.arm.Store(true)
	r.sp.RunNext()
	if r.sp.Pending() != 0 || r.get("A").State != api.StateQueued {
		t.Fatalf("%+v", r.get("A"))
	}
	next, err := r.eng.Flush(context.Background())
	if err != nil || !next.Equal(r.clock.Now().Add(time.Second)) {
		t.Fatalf("next=%v err=%v: the retry is due after the first backoff", next, err)
	}
	r.clock.Advance(time.Second)
	r.settle()
	if a := r.get("A"); a.Outcome != api.OutcomePass || a.State != api.StateDone {
		t.Fatalf("%+v", a)
	}
}

func TestMergingADefaultBranchPushIntoAReuseRunKeepsItReuse(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("busy", "x", "0"))
	s := sub("A", "f1", "T1")
	s.Class = api.ClassReuse
	r.submit(s)
	s2 := sub("A", "main", "T1")
	s2.Class = api.ClassReuse
	res, err := r.eng.Submit(s2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Run.Class != api.ClassReuse || !res.Run.DefaultBranch {
		t.Fatalf("%+v", res.Run)
	}
	es, _ := r.store.ListOutbox()
	for _, e := range es {
		if e.Sha == hex40("A") && e.State == api.PostPending {
			t.Fatalf("a pending post over the standing success: %+v", e)
		}
	}
	// A fresh reuse submit on the default branch behaves the same.
	f := sub("B", "main", "T2")
	f.Class = api.ClassReuse
	r.submit(f)
	es, _ = r.store.ListOutbox()
	for _, e := range es {
		if e.Sha == hex40("B") {
			t.Fatalf("a reuse run posts only its result: %+v", e)
		}
	}
	r.settle()
	if a := r.get("A"); a.Outcome != api.OutcomePass {
		t.Fatalf("%+v", a)
	}
}

func TestAHeldMergeDetachesTheRunFromANormalHost(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("busy", "x", "0"))
	r.submit(sub("W", "w", "9"))
	r.submit(sub("X", "f1", "T1")) // a normal host
	r.submit(sub("Y", "f2", "T1")) // the same tree: attaches to X
	if r.get("Y").AttachedTo == "" {
		t.Fatal("Y should attach to X")
	}
	r.submit(sub("Y", "main", "T1")) // now someone waits on Y
	if y := r.get("Y"); y.AttachedTo != "" || y.Class != api.ClassHeld {
		t.Fatalf("%+v", y)
	}
	r.settle()
	pos := func(tag string) int {
		for i, id := range r.worker.Log {
			if id[len(id)-7:] == hex40(tag)[:7] {
				return i
			}
		}
		return -1
	}
	if !(pos("Y") >= 0 && pos("Y") < pos("W")) {
		t.Fatalf("Y goes before the normal runs: %v", r.worker.Log)
	}
}

func TestAGitHubRemoteSeenFirstInALaterPushGetsAStatus(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.submit(sub("A", "f1", "T1")) // the run knows only origin
	r.submit(twoRemotes(sub("A", "f1", "T1"), "mirror"))
	r.settle()
	if fin := r.finals("A"); len(fin) != 2 {
		t.Fatalf("the new remote got no status: %+v", fin)
	}
}

// Two clones of one GitHub repo have separate runs of the same sha. The second clone's cancel must not hide the first
// clone's pass.
func TestAnotherClonesErrorNeverHidesAPass(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.gh.Unknown = map[string]bool{hex40("A"): true}
	r.worker.On(hex40("A"), hubtest.Pass("ok"))
	r.submit(sub("A", "f1", "T1"))
	r.sp.RunAll()
	if _, err := r.eng.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := sub("A", "f1", "T1")
	s.Repo.CommonDir, s.Repo.MainDir = "/w/alpha2/.git", "/w/alpha2"
	second := r.submit(s)
	if err := r.eng.Cancel(second.ID); err != nil {
		t.Fatal(err)
	}
	r.gh.Land(hex40("A"))
	r.settle()
	posts := r.gh.Accepted(hex40("A"))
	if len(posts) == 0 || posts[len(posts)-1].State != api.PostSuccess {
		t.Fatalf("the commit passed in the first clone: %+v", posts)
	}
	for _, p := range posts {
		if p.State == api.PostError {
			t.Fatalf("an error must not be posted over a pass of the same sha: %+v", p)
		}
	}
	for _, id := range []string{second.ID} {
		if got, _ := r.eng.Get(id); got.State != api.StateDone {
			t.Fatalf("the cancelled run still ends: %+v", got)
		}
	}
	r.noErrors()
}

// The held verdict (due in 1s) must wake Serve. Serve slept until the outbox's next retry, minutes away.
func TestServeWakesForAHeldVerdict(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	fs := &failSave{MemStore: hubtest.NewMemStore()}
	r.store = fs
	r.restart()
	r.gh.Unknown = map[string]bool{hex40("Z"): true}
	r.submit(sub("Z", "fz", "TZ"))
	r.sp.RunAll() // Z passes; its final waits for GitHub
	for i := 0; i < 4; i++ {
		if _, err := r.eng.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(70 * time.Second)
	}
	if _, err := r.eng.Flush(context.Background()); err != nil { // the next outbox retry is about 5 minutes away
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = r.eng.Serve(ctx) }()
	waitWaiters(t, r.clock)

	ra := sub("A", "f1", "T1")
	ra.Class = api.ClassReuse // posts nothing before its final, so nothing else wakes Serve
	r.submit(ra)
	waitWaiters(t, r.clock)
	fs.fail.Store(true)
	r.sp.RunNext() // A's verdict cannot be saved: held, due in 1s
	// Serve may read the clock just before a step, so step the clock a second at a time. The outbox's own retry is
	// minutes away: if only that wakes Serve, the verdict is not retried within this minute.
	for i := 0; i < 60 && r.get("A").State == api.StateRunning; i++ {
		r.clock.Advance(time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	if r.get("A").State == api.StateRunning {
		t.Fatal("a minute later the held verdict, due after 1s, is still not retried")
	}
}

func waitWaiters(t *testing.T, c *hubtest.Clock) {
	t.Helper()
	waitFor(t, func() bool { return c.Waiting() > 0 })
}
