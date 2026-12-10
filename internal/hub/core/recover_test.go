package core_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
	"github.com/koficodedat/idem/internal/hub/store"
)

// seed writes a run as a crashed hub would have left it.
func seed(t *testing.T, st core.Store, tag string, mutate func(*api.Run)) api.Run {
	t.Helper()
	r := sub(tag, "feat-"+tag, tag)
	id, err := store.NewRunID(epoch, r.Sha)
	if err != nil {
		t.Fatal(err)
	}
	r.ID, r.Proto, r.Submitted, r.State = id, api.Proto, epoch, api.StateQueued
	mutate(&r)
	if err := st.Save(r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestARunThatWasActiveGoesBackInTheQueue(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.submit(sub("a", "feat", "1")) // dispatched; its worker never ran: the hub dies here
	r.restart()
	got := r.get("a")
	if got.Restarts != 1 || got.State != api.StatePreparing {
		t.Fatalf("it is requeued, counted, and dispatched again: %+v", got)
	}
	r.settle()
	if got := r.get("a"); got.State != api.StateDone || got.Outcome != api.OutcomePass || r.worker.CallsFor(hex40("a")) != 1 {
		t.Fatalf("%+v", got)
	}
	if len(r.finals("a")) != 1 {
		t.Fatal("one final post")
	}
}

func TestARunTheHubKeepsDyingOnEndsInAnError(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.submit(sub("a", "feat", "1"))
	for i := 1; i <= 3; i++ {
		r.restart()
		if got := r.get("a"); got.Restarts != i || got.State != api.StatePreparing {
			t.Fatalf("restart %d: %+v", i, got)
		}
	}
	r.restart() // the fourth
	got := r.get("a")
	if got.Outcome != api.OutcomeError || got.Reason != "restarted-too-often" {
		t.Fatalf("%+v", got)
	}
	r.settle()
	fin := r.finals("a")
	if len(fin) != 1 || fin[0].State != api.PostError || fin[0].Text != "not tested: restarted too often" {
		t.Fatalf("%+v", fin)
	}
	if r.worker.CallsFor(hex40("a")) != 0 {
		t.Fatal("no worker ever finished it")
	}
}

func TestAPostingRunGetsItsPostBack(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	seed(t, r.store, "a", func(x *api.Run) {
		x.State, x.Outcome, x.Detail = api.StatePosting, api.OutcomePass, "img=x 3s"
	})
	r.restart()
	r.settle()
	got := r.get("a")
	fin := r.finals("a")
	if got.State != api.StateDone || len(fin) != 1 || fin[0].Text != "img=x 3s" || fin[0].State != api.PostSuccess {
		t.Fatalf("run=%+v finals=%+v", got, fin)
	}
}

func TestADeliveredFinalPostIsNotSentAgain(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	run := seed(t, r.store, "a", func(x *api.Run) { x.State, x.Outcome = api.StatePosting, api.OutcomePass })
	// The hub died after GitHub took the post and before the run was marked done.
	if err := r.store.PutOutbox(api.OutboxEntry{
		ID: run.ID + "-final-acme_alpha", RunID: run.ID, RunAt: run.Submitted, Kind: api.PostFinal, Sha: run.Sha, Owner: "acme", Repo: "alpha",
		State: api.PostSuccess, Delivered: true, Created: epoch,
	}); err != nil {
		t.Fatal(err)
	}
	r.restart()
	r.settle()
	if r.gh.CallCount() != 0 {
		t.Fatalf("%d calls: a delivered post must not be sent again", r.gh.CallCount())
	}
	if r.get("a").State != api.StateDone {
		t.Fatalf("%+v", r.get("a"))
	}
}

func TestDeliveredMarkersOfDoneRunsAreCleared(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	run := seed(t, r.store, "a", func(x *api.Run) { x.State, x.Outcome = api.StateDone, api.OutcomePass })
	_ = r.store.PutOutbox(api.OutboxEntry{ID: run.ID + "-final-acme_alpha", RunID: run.ID, Kind: api.PostFinal, Sha: run.Sha, Delivered: true})
	r.restart()
	if es, _ := r.store.ListOutbox(); len(es) != 0 {
		t.Fatalf("%+v", es)
	}
}

func TestAQueuedRunKeepsItsPlaceAcrossARestart(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1})
	r.submit(sub("a", "one", "1"))
	r.submit(sub("b", "two", "2"))
	r.submit(sub("c", "three", "3"))
	r.restart()
	r.settle()
	if got := r.worker.Log; len(got) != 3 || got[0][len(got[0])-7:] != hex40("a")[:7] || got[2][len(got[2])-7:] != hex40("c")[:7] {
		t.Fatalf("order %v", got)
	}
}

func TestStartSurvivesCorruptFiles(t *testing.T) {
	st := diskStore(t)
	good := seed(t, st, "a", func(x *api.Run) {})
	if err := os.WriteFile(filepath.Join(st.Root(), "runs", "r-bad.json"), []byte(`{"id":"r-bad","sha":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(st.Root(), "outbox", "p-bad.json"), []byte(`nope`), 0o600); err != nil {
		t.Fatal(err)
	}
	var errs []error
	eng := core.New(core.Options{
		Store: st, Worker: hubtest.NewWorker(), Poster: &hubtest.GitHub{}, Clock: hubtest.NewClock(epoch),
		Spawn: func(func()) {}, OnError: func(err error) { errs = append(errs, err) },
	})
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runs := eng.Runs(); len(runs) != 1 || runs[0].ID != good.ID {
		t.Fatalf("%+v", runs)
	}
	if len(errs) == 0 {
		t.Fatal("the quarantined file must be reported")
	}
	if q, _ := os.ReadDir(filepath.Join(st.Root(), "quarantine")); len(q) != 2 {
		t.Fatalf("quarantine has %d files", len(q))
	}
}

func TestARunOnRealDiskEndsOnceAcrossARestart(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	r.store = diskStore(t)
	r.restart()
	r.worker.On(hex40("a"), hubtest.Pass("img=x 1s"))
	r.submit(sub("a", "feat", "1"))
	r.restart() // before the worker ran
	r.settle()
	r.restart() // after everything
	r.settle()
	fin := r.finals("a")
	if got := r.get("a"); got.State != api.StateDone || len(fin) != 1 {
		t.Fatalf("run=%+v finals=%+v", got, fin)
	}
	if r.gh.Repeats != 0 {
		t.Fatalf("%d repeated posts", r.gh.Repeats)
	}
	r.noErrors()
}

func TestSubmitRefusesWhenTheRunCannotBeWritten(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	ks := hubtest.NewKillStore(r.store, 1, false)
	eng := r.newEngine(ks)
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Submit(sub("a", "feat", "1")); err == nil {
		t.Fatal("a push whose run cannot be written must be refused")
	}
	if runs, _, _ := r.store.LoadRuns(); len(runs) != 0 {
		t.Fatal("a run exists only once its file is on disk")
	}
}

func TestTwoRunsOfOneShaInOneSecondGetDifferentIDs(t *testing.T) {
	r := newRig(t, policy.DefaultSettings())
	first, _ := r.eng.Submit(sub("a", "feat", "1"))
	r.sp.RunAll()
	r.settle() // done
	// The same sha is pushed again in the same fake second. The first run is done, so this is a new run.
	second, err := r.eng.Submit(sub("a", "feat", "1"))
	if err != nil || second.Duplicate || second.Run.ID == first.Run.ID {
		t.Fatalf("%+v %v", second, err)
	}
}
