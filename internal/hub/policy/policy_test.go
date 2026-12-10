package policy

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

var t0 = time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

// mk builds a queued run in repo "alpha" on branch "feat" with a tree named after its id. n orders submission.
func mk(id string, n int, opts ...func(*api.Run)) api.Run {
	r := api.Run{
		ID: id, Proto: api.Proto,
		Repo:      api.RepoRef{CommonDir: "/w/alpha/.git"},
		Sha:       "sha-" + id,
		Tree:      "tree-" + id,
		Ref:       "refs/heads/feat",
		Class:     api.ClassNormal,
		State:     api.StateQueued,
		Submitted: t0.Add(time.Duration(n) * time.Second),
	}
	for _, o := range opts {
		o(&r)
	}
	return r
}

func state(s api.State) func(*api.Run)  { return func(r *api.Run) { r.State = s } }
func tree(t string) func(*api.Run)      { return func(r *api.Run) { r.Tree = t } }
func ref(x string) func(*api.Run)       { return func(r *api.Run) { r.Ref = "refs/heads/" + x } }
func repo(dir string) func(*api.Run)    { return func(r *api.Run) { r.Repo.CommonDir = dir } }
func class(c api.Class) func(*api.Run)  { return func(r *api.Run) { r.Class = c } }
func attached(id string) func(*api.Run) { return func(r *api.Run) { r.AttachedTo = id } }
func defaultBranch() func(*api.Run) {
	return func(r *api.Run) { r.DefaultBranch = true; r.Ref = "refs/heads/main" }
}
func outcome(o api.Outcome) func(*api.Run) { return func(r *api.Run) { r.Outcome = o } }
func restarts(n int) func(*api.Run)        { return func(r *api.Run) { r.Restarts = n } }
func requeued(reasons ...string) func(*api.Run) {
	return func(r *api.Run) { r.Requeued = reasons; r.Attempt = len(reasons) }
}

// replay runs one event and applies the decisions in order, as the engine does. It returns the new snapshot and
// the decisions.
func replay(runs []api.Run, ev Event, set Settings) ([]api.Run, []Decision) {
	ds := Step(runs, ev, set, t0.Add(time.Hour))
	out := append([]api.Run(nil), runs...)
	for _, d := range ds {
		for i := range out {
			if out[i].ID == d.RunID {
				out[i] = Apply(out[i], d, t0.Add(time.Hour))
			}
		}
	}
	return out, ds
}

func get(runs []api.Run, id string) api.Run {
	for _, r := range runs {
		if r.ID == id {
			return r
		}
	}
	panic("no run " + id)
}

func ids(ds []Decision, op Op) string {
	var out []string
	for _, d := range ds {
		if d.Op == op {
			out = append(out, d.RunID)
		}
	}
	return strings.Join(out, ",")
}

func TestSubmitSupersedesOlderQueuedRunsOfTheBranch(t *testing.T) {
	runs := []api.Run{
		mk("a", 1),
		mk("b", 2),
		mk("c", 3, ref("other")),         // another branch: untouched
		mk("d", 4, repo("/w/beta/.git")), // another repo: untouched
		mk("n", 5),
	}
	got, ds := replay(runs, Submitted{}, DefaultSettings())
	for _, id := range []string{"a", "b"} {
		r := get(got, id)
		if r.State != api.StatePosting || r.Outcome != api.OutcomeSuperseded || r.SupersededBy != "sha-n" {
			t.Errorf("%s: %+v", id, r)
		}
		if r.Detail != "cancelled: superseded by "+short("sha-n") {
			t.Errorf("%s detail %q", id, r.Detail)
		}
	}
	for _, id := range []string{"c", "d", "n"} {
		if r := get(got, id); r.Outcome != api.OutcomeNone {
			t.Errorf("%s must not be superseded: %+v", id, r)
		}
	}
	if ids(ds, OpFinish) != "a,b" {
		t.Errorf("decisions %+v", ds)
	}
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func TestSubmitInterruptsARunningRunUnlessKeepRunning(t *testing.T) {
	runs := []api.Run{mk("old", 1, state(api.StateRunning)), mk("n", 2)}

	got, ds := replay(runs, Submitted{}, DefaultSettings())
	if ids(ds, OpInterrupt) != "old" {
		t.Fatalf("want an interrupt of old, got %+v", ds)
	}
	if r := get(got, "old"); r.Outcome != api.OutcomeSuperseded || r.State != api.StatePosting {
		t.Fatalf("old: %+v", r)
	}

	set := DefaultSettings()
	set.KeepRunning = true
	got, ds = replay(runs, Submitted{}, set)
	if ids(ds, OpInterrupt) != "" || get(got, "old").State != api.StateRunning {
		t.Fatalf("KeepRunning must leave the running run alone: %+v", ds)
	}
}

func TestKeepRunningStillDropsQueuedRuns(t *testing.T) {
	set := DefaultSettings()
	set.KeepRunning = true
	got, _ := replay([]api.Run{mk("old", 1), mk("n", 2)}, Submitted{}, set)
	if get(got, "old").Outcome != api.OutcomeSuperseded {
		t.Fatal("a queued run is always dropped")
	}
}

func TestPostingRunIsNotSuperseded(t *testing.T) {
	runs := []api.Run{mk("old", 1, state(api.StatePosting), outcome(api.OutcomePass)), mk("n", 2)}
	got, ds := replay(runs, Submitted{}, DefaultSettings())
	if get(got, "old").Outcome != api.OutcomePass {
		t.Fatalf("its outcome is decided: %+v %+v", get(got, "old"), ds)
	}
}

func TestDefaultBranchRunsAreNeverSuperseded(t *testing.T) {
	runs := []api.Run{
		mk("m1", 1, defaultBranch()),
		mk("m2", 2, defaultBranch(), state(api.StateRunning)),
		mk("m3", 3, defaultBranch()),
	}
	got, ds := replay(runs, Submitted{}, DefaultSettings())
	for _, r := range got {
		if r.Outcome != api.OutcomeNone {
			t.Errorf("%s was ended: %+v", r.ID, r)
		}
	}
	if ids(ds, OpFinish) != "" || ids(ds, OpInterrupt) != "" {
		t.Fatalf("decisions %+v", ds)
	}
}

func TestNewestPushSameTreeAttachesInsteadOfCancelling(t *testing.T) {
	runs := []api.Run{
		mk("old", 1, tree("T"), state(api.StateRunning)),
		mk("n", 2, tree("T")),
	}
	got, ds := replay(runs, Submitted{}, DefaultSettings())
	if r := get(got, "old"); r.State != api.StateRunning || r.Outcome != api.OutcomeNone {
		t.Fatalf("the running run must be left alone: %+v", r)
	}
	if r := get(got, "n"); r.AttachedTo != "old" || r.State != api.StateQueued {
		t.Fatalf("n must attach to old: %+v", r)
	}
	if ids(ds, OpAttach) != "n" {
		t.Fatalf("decisions %+v", ds)
	}
}

func TestSameTreeOnAnotherBranchAttaches(t *testing.T) {
	runs := []api.Run{mk("a", 1, tree("T"), ref("one")), mk("b", 2, tree("T"), ref("two"))}
	got, _ := replay(runs, Submitted{}, DefaultSettings())
	if get(got, "b").AttachedTo != "a" {
		t.Fatalf("b: %+v", get(got, "b"))
	}
	if get(got, "a").Outcome != api.OutcomeNone {
		t.Fatal("a must not change")
	}
}

func TestSameTreeInAnotherRepoDoesNotAttach(t *testing.T) {
	runs := []api.Run{mk("a", 1, tree("T")), mk("b", 2, tree("T"), repo("/w/beta/.git"))}
	got, _ := replay(runs, Submitted{}, DefaultSettings())
	if get(got, "b").AttachedTo != "" {
		t.Fatal("trees from two repos are different things")
	}
}

func TestHeldRunDoesNotWaitOnANormalHost(t *testing.T) {
	runs := []api.Run{mk("a", 1, tree("T"), ref("f")), mk("m", 2, tree("T"), defaultBranch())}
	got, _ := replay(runs, Submitted{}, DefaultSettings())
	if get(got, "m").AttachedTo != "" {
		t.Fatal("a held run (someone waits on the push) must not queue behind a normal run")
	}
	// The other way round is fine: a normal run may ride on a held one.
	runs = []api.Run{mk("m", 1, tree("T"), defaultBranch()), mk("a", 2, tree("T"), ref("f"))}
	got, _ = replay(runs, Submitted{}, DefaultSettings())
	if get(got, "a").AttachedTo != "m" {
		t.Fatalf("a: %+v", get(got, "a"))
	}
}

func TestAttachedRunsAreNotDispatched(t *testing.T) {
	runs := []api.Run{mk("a", 1, tree("T")), mk("b", 2, tree("T"))}
	_, ds := replay(runs, Submitted{}, DefaultSettings())
	if ids(ds, OpDispatch) != "a" {
		t.Fatalf("only the host runs: %+v", ds)
	}
}

func TestAttachedRunsAreOnlyAttachedToRoots(t *testing.T) {
	runs := []api.Run{mk("a", 1, tree("T")), mk("b", 2, tree("T")), mk("c", 3, tree("T"))}
	got, _ := replay(runs, Submitted{}, DefaultSettings())
	if get(got, "b").AttachedTo != "a" || get(got, "c").AttachedTo != "a" {
		t.Fatalf("b=%q c=%q, both must attach to a", get(got, "b").AttachedTo, get(got, "c").AttachedTo)
	}
}

func TestSupersedeSkipsOlderRunWithTheNewTreeButCancelsTheOthers(t *testing.T) {
	// a has the new tree, b has another. The newest push n has a's tree.
	runs := []api.Run{mk("a", 1, tree("T")), mk("b", 2, tree("U")), mk("n", 3, tree("T"))}
	got, _ := replay(runs, Submitted{}, DefaultSettings())
	if get(got, "a").Outcome != api.OutcomeNone || get(got, "b").Outcome != api.OutcomeSuperseded {
		t.Fatalf("a=%+v b=%+v", get(got, "a"), get(got, "b"))
	}
	if get(got, "n").AttachedTo != "a" {
		t.Fatalf("n=%+v", get(got, "n"))
	}
}

func TestChildTakesTheHostsResult(t *testing.T) {
	runs := []api.Run{
		mk("host", 1, tree("T"), state(api.StateRunning)),
		mk("kid", 2, tree("T"), attached("host")),
	}
	got, _ := replay(runs, Finished{RunID: "host", Verdict: api.Verdict{Kind: api.VerdictPass, Detail: "img=x 5s"}}, DefaultSettings())
	for _, id := range []string{"host", "kid"} {
		r := get(got, id)
		if r.Outcome != api.OutcomePass || r.State != api.StatePosting || r.Detail != "img=x 5s" {
			t.Errorf("%s: %+v", id, r)
		}
	}
}

func TestChildIsReleasedWhenTheHostIsSuperseded(t *testing.T) {
	// The host is on branch one; the child, on branch two, rode on it. A new push to branch one ends the host.
	runs := []api.Run{
		mk("host", 1, tree("T"), ref("one")),
		mk("kid", 2, tree("T"), ref("two"), attached("host")),
		mk("n", 3, tree("U"), ref("one")),
	}
	got, _ := replay(runs, Submitted{}, DefaultSettings())
	if get(got, "host").Outcome != api.OutcomeSuperseded {
		t.Fatalf("host: %+v", get(got, "host"))
	}
	kid := get(got, "kid")
	if kid.Outcome != api.OutcomeNone || kid.AttachedTo != "" {
		t.Fatalf("the child must be released and keep waiting: %+v", kid)
	}
}

func TestChildIsReleasedWhenTheHostIsGone(t *testing.T) {
	got, _ := replay([]api.Run{mk("kid", 2, attached("missing"))}, Tick{}, DefaultSettings())
	if get(got, "kid").AttachedTo != "" {
		t.Fatal("a child of a missing host must be released")
	}
}

func TestChildOfAFinishedHostResolvesAfterARestart(t *testing.T) {
	// The hub died after the host reached posting and before the child was finished.
	runs := []api.Run{
		mk("host", 1, state(api.StatePosting), outcome(api.OutcomeFailure), func(r *api.Run) { r.Detail = "failed: e2e" }),
		mk("kid", 2, attached("host")),
	}
	got, _ := replay(runs, Recovered{}, DefaultSettings())
	if r := get(got, "kid"); r.Outcome != api.OutcomeFailure || r.Detail != "failed: e2e" {
		t.Fatalf("kid: %+v", r)
	}
}

func TestChildOfACancelledHostIsReleased(t *testing.T) {
	runs := []api.Run{mk("host", 1), mk("kid", 2, attached("host"))}
	got, _ := replay(runs, Cancel{RunID: "host"}, DefaultSettings())
	if get(got, "host").Outcome != api.OutcomeCancelled || get(got, "kid").AttachedTo != "" {
		t.Fatalf("host=%+v kid=%+v", get(got, "host"), get(got, "kid"))
	}
}

func TestDispatchHonoursTheCapAndFIFO(t *testing.T) {
	var runs []api.Run
	for i := 0; i < 9; i++ {
		runs = append(runs, mk(fmt.Sprintf("r%d", i), i, ref(fmt.Sprintf("b%d", i)), repo(fmt.Sprintf("/w/%d/.git", i%3))))
	}
	runs[0].State = api.StateRunning
	got, ds := replay(runs, Tick{}, DefaultSettings())
	if ids(ds, OpDispatch) != "r1,r2,r3,r4,r5" {
		t.Fatalf("dispatched %q, want r1..r5 (r0 already runs, cap 6)", ids(ds, OpDispatch))
	}
	if n := countActive(got); n != 6 {
		t.Fatalf("active %d", n)
	}
	// A slot frees up: the next in line goes.
	got[0] = Apply(got[0], Decision{Op: OpFinish, RunID: "r0", Outcome: api.OutcomePass}, t0)
	_, ds = replay(got, Tick{}, DefaultSettings())
	if ids(ds, OpDispatch) != "r6" {
		t.Fatalf("dispatched %q", ids(ds, OpDispatch))
	}
}

func countActive(runs []api.Run) int {
	n := 0
	for _, r := range runs {
		if r.State.Active() {
			n++
		}
	}
	return n
}

func TestCapIsConfigurable(t *testing.T) {
	runs := []api.Run{mk("a", 1, ref("a")), mk("b", 2, ref("b")), mk("c", 3, ref("c"))}
	_, ds := replay(runs, Tick{}, Settings{Cap: 2})
	if ids(ds, OpDispatch) != "a,b" {
		t.Fatalf("dispatched %q", ids(ds, OpDispatch))
	}
}

func TestHeldRunsGoFirst(t *testing.T) {
	runs := []api.Run{
		mk("n1", 1, ref("a")), mk("n2", 2, ref("b")), mk("n3", 3, ref("c")),
		mk("h1", 4, defaultBranch()), mk("h2", 5, class(api.ClassHeld), ref("d")),
	}
	_, ds := replay(runs, Tick{}, Settings{Cap: 3})
	if ids(ds, OpDispatch) != "h1,h2,n1" {
		t.Fatalf("dispatched %q, want held first then FIFO", ids(ds, OpDispatch))
	}
}

func TestRunsAlreadyActiveAreNotDispatchedAgain(t *testing.T) {
	runs := []api.Run{mk("a", 1, state(api.StatePreparing), ref("a")), mk("b", 2, state(api.StateRunning), ref("b")), mk("c", 3, ref("c"))}
	_, ds := replay(runs, Tick{}, DefaultSettings())
	if ids(ds, OpDispatch) != "c" {
		t.Fatalf("dispatched %q", ids(ds, OpDispatch))
	}
}

func TestStartedMovesPreparingToRunning(t *testing.T) {
	runs := []api.Run{mk("a", 1, state(api.StatePreparing))}
	got, _ := replay(runs, Started{RunID: "a"}, DefaultSettings())
	if r := get(got, "a"); r.State != api.StateRunning || r.Started.IsZero() {
		t.Fatalf("%+v", r)
	}
	// A late Started after the run ended changes nothing.
	runs = []api.Run{mk("a", 1, state(api.StatePosting), outcome(api.OutcomePass))}
	got, ds := replay(runs, Started{RunID: "a"}, DefaultSettings())
	if len(ds) != 0 || get(got, "a").State != api.StatePosting {
		t.Fatalf("ds=%+v", ds)
	}
}

func TestVerdicts(t *testing.T) {
	running := func(opts ...func(*api.Run)) []api.Run {
		return []api.Run{mk("a", 1, append([]func(*api.Run){state(api.StateRunning)}, opts...)...)}
	}
	cases := []struct {
		name    string
		runs    []api.Run
		v       api.Verdict
		state   api.State
		outcome api.Outcome
		detail  string
		attempt int
	}{
		{"pass", running(), api.Verdict{Kind: api.VerdictPass, Detail: "ok"}, api.StatePosting, api.OutcomePass, "ok", 0},
		{"failure", running(), api.Verdict{Kind: api.VerdictFailure, Detail: "failed: e2e"}, api.StatePosting, api.OutcomeFailure, "failed: e2e", 0},
		{"first not-tested requeues", running(), api.Verdict{Kind: api.VerdictNotTested, Reason: "timeout", Detail: "e2e too slow"}, api.StatePreparing /* requeued, then dispatched again */, api.OutcomeNone, "", 1},
		{"same reason twice ends", running(requeued("timeout")), api.Verdict{Kind: api.VerdictNotTested, Reason: "timeout", Detail: "e2e too slow twice"}, api.StatePosting, api.OutcomeNotTested, "not tested: e2e too slow twice", 1},
		{"a new reason requeues once more", running(requeued("timeout")), api.Verdict{Kind: api.VerdictNotTested, Reason: "docker-down"}, api.StatePreparing, api.OutcomeNone, "", 2},
		// Both reasons are one thing to a run: Docker failed it. A second Docker death ends it, whichever way it was named.
		{"docker after docker-down ends", running(requeued("docker-down")), api.Verdict{Kind: api.VerdictNotTested, Reason: "docker"}, api.StatePosting, api.OutcomeNotTested, "", 1},
		{"docker-down after docker ends", running(requeued("docker")), api.Verdict{Kind: api.VerdictNotTested, Reason: "docker-down"}, api.StatePosting, api.OutcomeNotTested, "", 1},
		{"error ends at once", running(), api.Verdict{Kind: api.VerdictError, Reason: "image", Detail: "bump the image"}, api.StatePosting, api.OutcomeError, "not tested: bump the image", 0},
		{"a reasonless not-tested still requeues only once", running(requeued("unknown")), api.Verdict{Kind: api.VerdictNotTested}, api.StatePosting, api.OutcomeNotTested, "not tested: unknown", 1},
	}
	for _, c := range cases {
		got, _ := replay(c.runs, Finished{RunID: "a", Verdict: c.v}, DefaultSettings())
		r := get(got, "a")
		if r.State != c.state || r.Outcome != c.outcome || r.Attempt != c.attempt || (c.detail != "" && r.Detail != c.detail) {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
}

func TestARunThatKeepsBeingNotTestedGivesUpAfterThreeRequeues(t *testing.T) {
	run := mk("a", 1, state(api.StateRunning), requeued("one", "two", "three"))
	got, _ := replay([]api.Run{run}, Finished{RunID: "a", Verdict: api.Verdict{Kind: api.VerdictNotTested, Reason: "four"}}, Settings{Paused: true})
	r := get(got, "a")
	if r.Outcome != api.OutcomeNotTested || r.Reason != "gave-up" || r.Detail != "not tested: gave up after 3 attempts" || r.Attempt != 3 {
		t.Fatalf("%+v", r)
	}
	run = mk("a", 1, state(api.StateRunning), requeued("one", "two"))
	got, _ = replay([]api.Run{run}, Finished{RunID: "a", Verdict: api.Verdict{Kind: api.VerdictNotTested, Reason: "three"}}, Settings{Paused: true})
	if r := get(got, "a"); r.Outcome != api.OutcomeNone || r.Attempt != 3 {
		t.Fatalf("the third requeue is still allowed: %+v", r)
	}
}

func TestWorkersStillStoppingHoldTheirSlots(t *testing.T) {
	runs := []api.Run{mk("a", 1, ref("a")), mk("b", 2, ref("b")), mk("c", 3, ref("c"))}
	live := map[string]bool{"gone1": true, "gone2": true} // workers of runs that ended
	_, ds := replay(runs, Tick{}, Settings{Cap: 3, Live: live})
	if ids(ds, OpDispatch) != "a" {
		t.Fatalf("dispatched %q, want one free slot", ids(ds, OpDispatch))
	}
	live["gone3"], live["gone4"] = true, true
	_, ds = replay(runs, Tick{}, Settings{Cap: 3, Live: live})
	if len(ds) != 0 {
		t.Fatalf("more stopping workers than slots: %+v", ds)
	}
}

// The worker of a run that is superseded by this very event is still live: its slot is not free yet.
func TestARunSupersededNowKeepsItsSlotUntilItsWorkerReturns(t *testing.T) {
	runs := []api.Run{mk("old", 1, state(api.StateRunning)), mk("n", 2)}
	_, ds := replay(runs, Submitted{}, Settings{Cap: 1, Live: map[string]bool{"old": true}})
	if ids(ds, OpInterrupt) != "old" || ids(ds, OpDispatch) != "" {
		t.Fatalf("%+v", ds)
	}
	_, ds = replay(runs, Submitted{}, Settings{Cap: 1})
	if ids(ds, OpDispatch) != "n" {
		t.Fatalf("with no live worker the slot is free: %+v", ds)
	}
}

// A live worker of a run that is still active is counted once, as active.
func TestAnActiveRunsLiveWorkerIsNotCountedTwice(t *testing.T) {
	runs := []api.Run{mk("a", 1, state(api.StateRunning), ref("a")), mk("b", 2, ref("b"))}
	_, ds := replay(runs, Tick{}, Settings{Cap: 2, Live: map[string]bool{"a": true}})
	if ids(ds, OpDispatch) != "b" {
		t.Fatalf("%+v", ds)
	}
}

func TestRequeueKeepsTheOriginalPlaceInTheQueue(t *testing.T) {
	runs := []api.Run{mk("a", 1, state(api.StateRunning), ref("a")), mk("b", 2, ref("b"))}
	got, _ := replay(runs, Finished{RunID: "a", Verdict: api.Verdict{Kind: api.VerdictNotTested, Reason: "x"}}, Settings{Cap: 1})
	if !get(got, "a").Submitted.Equal(runs[0].Submitted) {
		t.Fatal("Submitted must not change")
	}
	if get(got, "a").State != api.StatePreparing || get(got, "b").State != api.StateQueued {
		t.Fatalf("a is first in line again: a=%s b=%s", get(got, "a").State, get(got, "b").State)
	}
}

func TestFinishedForAnUnknownOrIdleRunDoesNothing(t *testing.T) {
	runs := []api.Run{mk("q", 1), mk("p", 2, state(api.StatePosting), outcome(api.OutcomePass), ref("p"))}
	for _, id := range []string{"q", "p", "nope"} {
		_, ds := replay(runs, Finished{RunID: id, Verdict: api.Verdict{Kind: api.VerdictFailure}}, Settings{Paused: true})
		if ids(ds, OpFinish) != "" {
			t.Errorf("%s: %+v", id, ds)
		}
	}
}

func TestRecoveredRequeuesActiveRunsAndCountsTheRestart(t *testing.T) {
	runs := []api.Run{
		mk("run", 1, state(api.StateRunning), ref("a")),
		mk("prep", 2, state(api.StatePreparing), ref("b"), restarts(2)),
		mk("post", 3, state(api.StatePosting), outcome(api.OutcomePass), ref("c")),
		mk("done", 4, state(api.StateDone), outcome(api.OutcomePass), ref("d")),
		mk("queued", 5, ref("e")),
	}
	got, _ := replay(runs, Recovered{}, Settings{Paused: true})
	if r := get(got, "run"); r.Restarts != 1 || r.Attempt != 0 {
		t.Fatalf("run: %+v", r)
	}
	if r := get(got, "prep"); r.Restarts != 3 || r.Outcome != api.OutcomeNone {
		t.Fatalf("prep: %+v (the third restart is still allowed)", r)
	}
	for _, id := range []string{"post", "done"} {
		if !reflect.DeepEqual(get(got, id), get(runs, id)) {
			t.Errorf("%s must not change: %+v", id, get(got, id))
		}
	}
}

func TestRecoveredGivesUpAfterThreeRestarts(t *testing.T) {
	runs := []api.Run{mk("loop", 1, state(api.StateRunning), restarts(3))}
	got, _ := replay(runs, Recovered{}, DefaultSettings())
	r := get(got, "loop")
	if r.Outcome != api.OutcomeError || r.State != api.StatePosting || r.Reason != "restarted-too-often" {
		t.Fatalf("%+v", r)
	}
	if r.Detail != "not tested: restarted too often" {
		t.Fatalf("detail %q", r.Detail)
	}
}

func TestOwnerCancel(t *testing.T) {
	runs := []api.Run{
		mk("q", 1, ref("a")), mk("act", 2, state(api.StateRunning), ref("b")),
		mk("post", 3, state(api.StatePosting), outcome(api.OutcomePass), ref("c")),
		mk("m", 4, defaultBranch()),
	}
	for id, wantOp := range map[string]Op{"q": OpFinish, "act": OpInterrupt, "m": OpFinish} {
		got, ds := replay(runs, Cancel{RunID: id}, DefaultSettings())
		if len(ds) == 0 || ds[0].Op != wantOp {
			t.Errorf("%s: decisions %+v", id, ds)
		}
		r := get(got, id)
		if r.Outcome != api.OutcomeCancelled || r.Detail != "cancelled: by the owner" {
			t.Errorf("%s: %+v (the owner may cancel the default branch)", id, r)
		}
	}
	_, ds := replay(runs, Cancel{RunID: "post"}, DefaultSettings())
	if ids(ds, OpFinish) != "" {
		t.Fatalf("a posting run cannot be cancelled: %+v", ds)
	}
}

func TestBranchDeletedDropsQueuedRunsOfThatBranchOnly(t *testing.T) {
	runs := []api.Run{
		mk("q", 1), mk("act", 2, state(api.StateRunning)),
		mk("other", 3, ref("other")), mk("beta", 4, repo("/w/beta/.git")),
		mk("m", 5, defaultBranch()),
	}
	got, _ := replay(runs, BranchDeleted{CommonDir: "/w/alpha/.git", Ref: "refs/heads/feat"}, Settings{Paused: true})
	if r := get(got, "q"); r.Outcome != api.OutcomeCancelled || r.Detail != "cancelled: branch deleted" {
		t.Fatalf("q: %+v", r)
	}
	for _, id := range []string{"act", "other", "beta", "m"} {
		if get(got, id).Outcome != api.OutcomeNone {
			t.Errorf("%s must not be dropped", id)
		}
	}
	got, _ = replay(runs, BranchDeleted{CommonDir: "/w/alpha/.git", Ref: "refs/heads/main"}, Settings{Paused: true})
	if get(got, "m").Outcome != api.OutcomeNone {
		t.Fatal("never on the default branch")
	}
}

func TestDoneRunsNeverChange(t *testing.T) {
	done := mk("d", 1, state(api.StateDone), outcome(api.OutcomePass))
	for _, op := range []Op{OpDispatch, OpStart, OpRequeue, OpFinish, OpInterrupt, OpAttach, OpRelease, OpDone} {
		got := Apply(done, Decision{Op: op, RunID: "d", Outcome: api.OutcomeFailure, By: "x", Restart: true}, t0)
		if !reflect.DeepEqual(got, done) {
			t.Errorf("%s changed a done run: %+v", op, got)
		}
	}
	events := []Event{Submitted{}, Tick{}, Recovered{}, Cancel{RunID: "d"}, Started{RunID: "d"},
		Finished{RunID: "d", Verdict: api.Verdict{Kind: api.VerdictFailure}}, BranchDeleted{CommonDir: "/w/alpha/.git", Ref: "refs/heads/feat"}}
	for _, ev := range events {
		if ds := Step([]api.Run{done}, ev, DefaultSettings(), t0); len(ds) != 0 {
			t.Errorf("%T produced %+v for a done run", ev, ds)
		}
	}
}

func TestApplyIgnoresMovesThatDoNotFit(t *testing.T) {
	q := mk("q", 1)
	for _, d := range []Decision{{Op: OpStart}, {Op: OpRequeue}, {Op: OpDone}, {Op: OpRelease}} {
		if got := Apply(q, d, t0); !reflect.DeepEqual(got, q) {
			t.Errorf("%s changed a queued run: %+v", d.Op, got)
		}
	}
	p := mk("p", 1, state(api.StatePosting), outcome(api.OutcomePass))
	for _, d := range []Decision{{Op: OpDispatch}, {Op: OpFinish, Outcome: api.OutcomeFailure}, {Op: OpInterrupt, Outcome: api.OutcomeCancelled}, {Op: OpRequeue}} {
		if got := Apply(p, d, t0); !reflect.DeepEqual(got, p) {
			t.Errorf("%s changed a posting run: %+v", d.Op, got)
		}
	}
	if got := Apply(p, Decision{Op: OpDone}, t0); got.State != api.StateDone {
		t.Fatalf("posting -> done: %+v", got)
	}
}

func TestFindDuplicate(t *testing.T) {
	runs := []api.Run{
		mk("q", 1),
		mk("old", 2, state(api.StateDone), outcome(api.OutcomePass), func(r *api.Run) { r.Sha = "sha-done" }),
		mk("sup", 3, state(api.StatePosting), outcome(api.OutcomeSuperseded), func(r *api.Run) { r.Sha = "sha-sup" }),
		mk("p", 4, state(api.StatePosting), outcome(api.OutcomePass), func(r *api.Run) { r.Sha = "sha-p" }),
	}
	cases := map[string]string{"sha-q": "q", "sha-p": "p", "sha-done": "", "sha-sup": "", "sha-none": ""}
	for sha, want := range cases {
		got, ok := FindDuplicate(runs, "/w/alpha/.git", sha)
		if (want == "") == ok || got.ID != want {
			t.Errorf("%s: got %q ok=%v, want %q", sha, got.ID, ok, want)
		}
	}
	if _, ok := FindDuplicate(runs, "/w/beta/.git", "sha-q"); ok {
		t.Error("another repo is not a duplicate")
	}
}

func TestMergeAddsRemotesAndUpgradesTheClass(t *testing.T) {
	old := mk("a", 1, ref("f1"))
	old.Remotes = []string{"origin"}

	in := mk("a2", 2, defaultBranch())
	in.Sha = old.Sha
	in.Remotes = []string{"mirror", "origin"}
	got := Merge(old, in)
	if want := []string{"origin", "mirror"}; !reflect.DeepEqual(got.Remotes, want) {
		t.Fatalf("remotes %v, want %v (existing first, no repeats)", got.Remotes, want)
	}
	if !got.DefaultBranch || got.Class != api.ClassHeld || got.Ref != "refs/heads/main" {
		t.Fatalf("a push of the same sha to the default branch makes the run held: %+v", got)
	}
	if got.ID != old.ID || !got.Submitted.Equal(old.Submitted) || got.State != old.State {
		t.Fatalf("identity and state must not change: %+v", got)
	}

	held := mk("a3", 3, class(api.ClassHeld))
	if got := Merge(old, held); got.Class != api.ClassHeld || got.DefaultBranch {
		t.Fatalf("%+v", got)
	}
	if got := Merge(got, old); got.Class != api.ClassHeld {
		t.Fatal("a held run is never downgraded")
	}
	if got := Merge(old, old); !reflect.DeepEqual(got, old) {
		t.Fatalf("merging a run with itself changes nothing: %+v", got)
	}
}

// A reuse run has a pass record behind it and posts no pending. A push to the default branch keeps it out of the
// supersede rule and at the front, but must not change its class: held would queue a pending over the standing pass.
func TestMergeKeepsTheReuseClass(t *testing.T) {
	old := mk("a", 1, ref("f1"), class(api.ClassReuse))
	in := mk("a2", 2, defaultBranch(), class(api.ClassReuse))
	in.Sha = old.Sha
	got := Merge(old, in)
	if got.Class != api.ClassReuse || !got.DefaultBranch || got.Ref != "refs/heads/main" {
		t.Fatalf("%+v", got)
	}
	held := mk("a3", 3, class(api.ClassHeld))
	if got := Merge(old, held); got.Class != api.ClassReuse {
		t.Fatalf("even an explicit held submit does not make a reuse run held: %+v", got)
	}
}

func TestAReuseRunOnTheDefaultBranchGoesToTheFront(t *testing.T) {
	runs := []api.Run{mk("n", 1, ref("a")), mk("r", 2, class(api.ClassReuse), defaultBranch())}
	_, ds := replay(runs, Tick{}, Settings{Cap: 1})
	if ids(ds, OpDispatch) != "r" {
		t.Fatalf("%+v", ds)
	}
}

func TestMergeJoinsTheGitHubRemotesWithoutRepeats(t *testing.T) {
	old := mk("a", 1)
	old.Repo.GitHub = []api.GitHubRemote{{Remote: "origin", Owner: "acme", Name: "alpha"}}
	in := mk("a", 2)
	in.Repo.GitHub = []api.GitHubRemote{
		{Remote: "origin", Owner: "acme", Name: "alpha"},
		{Remote: "mirror", Owner: "acme", Name: "mirror"},
	}
	got := Merge(old, in)
	if len(got.Repo.GitHub) != 2 || got.Repo.GitHub[0].Remote != "origin" || got.Repo.GitHub[1].Remote != "mirror" {
		t.Fatalf("%+v", got.Repo.GitHub)
	}
	if len(old.Repo.GitHub) != 1 {
		t.Fatal("Merge changed its input")
	}
}

// A run that became held (a default-branch push merged into it) must not keep waiting on a normal host.
func TestAnAttachedRunThatBecameHeldIsReleased(t *testing.T) {
	runs := []api.Run{
		mk("host", 1, tree("T")),
		mk("kid", 2, tree("T"), ref("f2"), attached("host"), defaultBranch()),
	}
	got, ds := replay(runs, Tick{}, DefaultSettings())
	if ids(ds, OpRelease) != "kid" || get(got, "kid").AttachedTo != "" {
		t.Fatalf("%+v", ds)
	}
	// And it does not attach again to the normal host.
	if ids(ds, OpAttach) != "" {
		t.Fatalf("%+v", ds)
	}
	// A held host is fine.
	runs[0] = mk("host", 1, tree("T"), defaultBranch())
	if _, ds := replay(runs, Tick{}, Settings{Paused: true}); ids(ds, OpRelease) != "" {
		t.Fatalf("%+v", ds)
	}
}

func TestMergeDoesNotAliasTheInput(t *testing.T) {
	old := mk("a", 1)
	old.Remotes = []string{"origin"}
	in := mk("a", 2)
	in.Remotes = []string{"mirror"}
	_ = Merge(old, in)
	if len(old.Remotes) != 1 {
		t.Fatal("Merge changed its input")
	}
}

func TestQueuePositions(t *testing.T) {
	runs := []api.Run{
		mk("act", 1, state(api.StateRunning), ref("a")),
		mk("n1", 2, ref("b")), mk("n2", 3, ref("c")),
		mk("h", 4, defaultBranch()),
		mk("kid", 5, tree("tree-n2"), ref("e"), attached("n2")),
		mk("post", 6, state(api.StatePosting), outcome(api.OutcomePass), ref("f")),
	}
	pos := Positions(runs)
	want := map[string]int{"h": 1, "n1": 2, "n2": 3, "kid": 3}
	if !reflect.DeepEqual(pos, want) {
		t.Fatalf("positions %v, want %v", pos, want)
	}
	info := Info(runs, "n1")
	if info.Position != 2 || info.Waiting != 3 || info.Active != 1 {
		t.Fatalf("info %+v", info)
	}
	if got := Info(runs, "act"); got.Position != 0 || got.Active != 1 {
		t.Fatalf("an active run has no position: %+v", got)
	}
}

func TestStepDoesNotChangeItsInput(t *testing.T) {
	runs := []api.Run{mk("a", 1, state(api.StateRunning), restarts(1)), mk("b", 2)}
	runs[0].Requeued = []string{"x"}
	before := fmt.Sprintf("%+v", runs)
	Step(runs, Recovered{}, DefaultSettings(), t0)
	Step(runs, Submitted{}, DefaultSettings(), t0)
	if after := fmt.Sprintf("%+v", runs); after != before {
		t.Fatalf("snapshot changed:\n%s\n%s", before, after)
	}
}
