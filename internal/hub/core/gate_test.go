package core_test

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// turnWorker is a worker with one heavy job. It asks the gate for its turn, records the order of the turns and keeps
// the turn until the test lets the job go.
type turnWorker struct {
	mu       sync.Mutex
	order    []string // shas, in the order they got the turn
	ungated  []string // shas whose view was not a gate
	holding  int
	maxHold  int
	errs     map[string]error // the error Turn returned, by sha
	hold     map[string]chan struct{}
	panicSha string
}

func newTurnWorker() *turnWorker {
	return &turnWorker{hold: map[string]chan struct{}{}, errs: map[string]error{}}
}

func (w *turnWorker) gate(sha string) chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hold[sha] == nil {
		w.hold[sha] = make(chan struct{})
	}
	return w.hold[sha]
}

// let lets the job of sha end.
func (w *turnWorker) let(sha string) { close(w.gate(hex40(sha))) }

func (w *turnWorker) granted() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.order...)
}

func (w *turnWorker) Run(ctx context.Context, run api.Run, view core.View) api.Verdict {
	view.Started()
	g, ok := view.(core.Gate)
	if !ok {
		w.mu.Lock()
		w.ungated = append(w.ungated, run.Sha)
		w.mu.Unlock()
		return api.Verdict{Kind: api.VerdictPass}
	}
	release, err := g.Turn(ctx, "e2e", nil)
	if err != nil {
		w.mu.Lock()
		w.errs[run.Sha] = err
		w.mu.Unlock()
		return api.Verdict{Kind: api.VerdictNotTested, Reason: "stopped"}
	}
	w.mu.Lock()
	w.order = append(w.order, run.Sha)
	w.holding++
	w.maxHold = max(w.maxHold, w.holding)
	boom := run.Sha == w.panicSha
	w.mu.Unlock()
	if boom {
		panic("worker died holding the turn")
	}
	select {
	case <-w.gate(run.Sha):
	case <-ctx.Done():
	}
	w.mu.Lock()
	w.holding--
	w.mu.Unlock()
	release()
	return api.Verdict{Kind: api.VerdictPass}
}

// gateRig is an engine on real goroutines, because the gate blocks workers until it is their turn.
type gateRig struct {
	t     *testing.T
	eng   *core.Engine
	clock *hubtest.Clock
	w     *turnWorker
	store core.Store
}

func newGateRig(t *testing.T, set policy.Settings) *gateRig {
	t.Helper()
	g := &gateRig{t: t, clock: hubtest.NewClock(epoch), w: newTurnWorker(), store: hubtest.NewMemStore()}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	g.eng = core.New(core.Options{
		Store: g.store, Worker: g.w, Poster: &hubtest.GitHub{Clock: g.clock}, Clock: g.clock, Settings: set,
		OnError: func(err error) { t.Errorf("engine reported: %v", err) },
	})
	if err := g.eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *gateRig) submit(s api.Run) api.Run {
	g.t.Helper()
	res, err := g.eng.Submit(s)
	if err != nil {
		g.t.Fatal(err)
	}
	g.clock.Advance(time.Second)
	return res.Run
}

func (g *gateRig) until(what string, ok func() bool) {
	g.t.Helper()
	for i := 0; i < 500; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	g.t.Fatalf("timed out waiting for %s", what)
}

func (g *gateRig) waitingFor(n int) {
	g.t.Helper()
	g.until("runs waiting for the turn", func() bool { _, w := g.eng.HeavyLane(); return len(w) >= n })
}

func (g *gateRig) grantedIs(want ...string) {
	g.t.Helper()
	var shas []string
	for _, w := range want {
		shas = append(shas, hex40(w))
	}
	g.until("the turns to be given", func() bool { return len(g.w.granted()) >= len(shas) })
	if got := g.w.granted(); !reflect.DeepEqual(got, shas) {
		g.t.Fatalf("turns went to %v, want %v", names(got, want), want)
	}
}

// names maps shas back to the tags of want, for a readable failure.
func names(got []string, tags []string) []string {
	by := map[string]string{}
	for _, t := range tags {
		by[hex40(t)] = t
	}
	var out []string
	for _, s := range got {
		if by[s] != "" {
			out = append(out, by[s])
		} else {
			out = append(out, s[:7])
		}
	}
	return out
}

func inRepo(repo string, s api.Run) api.Run {
	s.Repo = api.RepoRef{
		CommonDir: "/w/" + repo + "/.git", MainDir: "/w/" + repo, Name: repo,
		GitHub: []api.GitHubRemote{{Remote: "origin", Owner: "acme", Name: repo}},
	}
	s.Source.Path = s.Repo.CommonDir
	return s
}

var fairSet = policy.Settings{Cap: 6, Fair: true}

// The hub gives the heavy lane out in its own order, not the order the runs asked: beta's run goes before alpha's
// second, because alpha had the last turn.
func TestHeavyTurnsFollowFairShare(t *testing.T) {
	g := newGateRig(t, fairSet)
	g.submit(sub("x", "bx", "x"))
	g.grantedIs("x")
	g.submit(sub("a2", "b2", "a2"))
	g.submit(sub("a3", "b3", "a3"))
	g.submit(inRepo("beta", sub("b1", "bb", "b1")))
	g.waitingFor(3)
	g.w.let("x")
	g.grantedIs("x", "b1")
	g.w.let("b1")
	g.grantedIs("x", "b1", "a2")
	g.w.let("a2")
	g.grantedIs("x", "b1", "a2", "a3")
	g.w.let("a3")
	g.w.mu.Lock()
	defer g.w.mu.Unlock()
	if g.w.maxHold != 1 {
		t.Errorf("%d runs held the heavy lane at once", g.w.maxHold)
	}
}

func TestHeldRunGetsTheNextTurn(t *testing.T) {
	g := newGateRig(t, fairSet)
	g.submit(sub("x", "bx", "x"))
	g.grantedIs("x")
	g.submit(inRepo("beta", sub("n1", "bn", "n1")))
	g.submit(sub("h", "main", "h")) // the default branch: someone waits on the push
	g.waitingFor(2)
	g.w.let("x")
	g.grantedIs("x", "h")
	g.w.let("h")
	g.grantedIs("x", "h", "n1")
	g.w.let("n1")
}

// policy: fifo is the rollback: the view is not a gate, so heavy jobs go to the store's FIFO as in slice 1.
func TestFIFOPolicyHasNoGate(t *testing.T) {
	g := newGateRig(t, policy.Settings{Cap: 6})
	g.submit(sub("x", "bx", "x"))
	g.until("the worker to return", func() bool {
		g.w.mu.Lock()
		defer g.w.mu.Unlock()
		return len(g.w.ungated) == 1
	})
	if len(g.w.granted()) != 0 {
		t.Error("a turn was given with policy fifo")
	}
}

func TestCancelledRunLeavesTheLine(t *testing.T) {
	g := newGateRig(t, fairSet)
	g.submit(sub("x", "bx", "x"))
	g.grantedIs("x")
	a2 := g.submit(sub("a2", "b2", "a2"))
	g.submit(sub("a3", "b3", "a3"))
	g.waitingFor(2)
	if err := g.eng.Cancel(a2.ID); err != nil {
		t.Fatal(err)
	}
	g.until("the cancelled run to leave the line", func() bool { _, w := g.eng.HeavyLane(); return len(w) == 1 })
	g.w.let("x")
	g.grantedIs("x", "a3")
	g.w.let("a3")
	g.until("the error to be recorded", func() bool {
		g.w.mu.Lock()
		defer g.w.mu.Unlock()
		return g.w.errs[hex40("a2")] != nil
	})
}

// A worker that dies holding the turn must not stop the lane for everyone after it.
func TestTurnOfAWorkerThatPanickedIsFreed(t *testing.T) {
	g := newGateRig(t, fairSet)
	g.w.panicSha = hex40("x")
	g.submit(sub("x", "bx", "x"))
	g.grantedIs("x")
	g.submit(inRepo("beta", sub("b1", "bb", "b1")))
	g.grantedIs("x", "b1")
	g.w.let("b1")
}

func TestHeavyAtIsKeptOnTheRunAndSurvivesARestart(t *testing.T) {
	g := newGateRig(t, fairSet)
	run := g.submit(sub("x", "bx", "x"))
	g.grantedIs("x")
	got, _ := g.eng.Get(run.ID)
	if got.HeavyAt.IsZero() {
		t.Fatal("the run does not record when it had the heavy lane")
	}
	runs, _, err := g.store.LoadRuns()
	if err != nil || len(runs) != 1 || !runs[0].HeavyAt.Equal(got.HeavyAt) {
		t.Errorf("on disk: %+v %v", runs, err)
	}
	g.w.let("x")
}
