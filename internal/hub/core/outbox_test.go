package core_test

import (
	"context"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
)

func entry(id string, kind api.PostKind) api.OutboxEntry {
	state := api.PostPending
	if kind == api.PostFinal {
		state = api.PostSuccess
	}
	return api.OutboxEntry{ID: id, RunID: "r-1", RunAt: epoch, Kind: kind, Sha: hex40("a"), Owner: "acme", Repo: "alpha", State: state}
}

// newerRun is an entry of a later run of the same sha.
func newerRun(e api.OutboxEntry) api.OutboxEntry {
	e.RunID, e.RunAt = "r-2", epoch.Add(time.Minute)
	return e
}

type outboxRig struct {
	t     *testing.T
	store *hubtest.MemStore
	clock *hubtest.Clock
	gh    *hubtest.GitHub
	box   *core.Outbox
}

func newOutboxRig(t *testing.T) *outboxRig {
	clk := hubtest.NewClock(epoch)
	gh := &hubtest.GitHub{Clock: clk}
	st := hubtest.NewMemStore()
	return &outboxRig{t: t, store: st, clock: clk, gh: gh, box: core.NewOutbox(st, gh, clk)}
}

func (o *outboxRig) flush() time.Time {
	o.t.Helper()
	next, err := o.box.Flush(context.Background())
	if err != nil {
		o.t.Fatal(err)
	}
	return next
}

func (o *outboxRig) get(id string) api.OutboxEntry {
	o.t.Helper()
	e, ok, err := o.store.GetOutbox(id)
	if err != nil || !ok {
		o.t.Fatalf("entry %s: ok=%v err=%v", id, ok, err)
	}
	return e
}

// The case the plan names (12.2): GitHub does not know the sha yet (422), then has a bad moment (5xx), then takes it.
func TestOutboxRetriesThrough422Then5xxThen201(t *testing.T) {
	o := newOutboxRig(t)
	o.gh.Script = []int{422, 503, 201}
	if err := o.box.Enqueue(entry("p-1", api.PostQueued)); err != nil {
		t.Fatal(err)
	}

	if next := o.flush(); !next.Equal(epoch.Add(5 * time.Second)) {
		t.Fatalf("after a 422 the next try is in 5s, got %v", next.Sub(epoch))
	}
	o.clock.Advance(4 * time.Second)
	o.flush()
	if o.gh.CallCount() != 1 {
		t.Fatalf("it must wait for the backoff: %d calls at +4s", o.gh.CallCount())
	}

	o.clock.Advance(time.Second) // +5s
	if next := o.flush(); !next.Equal(epoch.Add(20 * time.Second)) {
		t.Fatalf("after a 5xx the next try is 15s later, got +%v", next.Sub(epoch))
	}
	o.clock.Advance(14 * time.Second) // +19s
	o.flush()
	if o.gh.CallCount() != 2 {
		t.Fatalf("%d calls at +19s", o.gh.CallCount())
	}

	o.clock.Advance(time.Second) // +20s
	if next := o.flush(); !next.IsZero() {
		t.Fatalf("nothing left to try, got next=%v", next)
	}
	want := []struct {
		at     time.Duration
		status int
	}{{0, 422}, {5 * time.Second, 503}, {20 * time.Second, 201}}
	if len(o.gh.Calls) != len(want) {
		t.Fatalf("calls %+v", o.gh.Calls)
	}
	for i, w := range want {
		if c := o.gh.Calls[i]; c.Status != w.status || !c.At.Equal(epoch.Add(w.at)) {
			t.Errorf("call %d: %d at +%v, want %d at +%v", i, c.Status, c.At.Sub(epoch), w.status, w.at)
		}
	}
	e := o.get("p-1")
	if !e.Delivered || e.Attempts != 3 || e.LastStatus != 201 {
		t.Fatalf("entry %+v", e)
	}
	o.clock.Advance(time.Hour)
	o.flush()
	if o.gh.CallCount() != 3 {
		t.Fatal("a delivered entry must not be posted again")
	}
}

func TestBackoff(t *testing.T) {
	for attempts, want := range map[int]time.Duration{
		0: 5 * time.Second, 1: 5 * time.Second, 2: 15 * time.Second, 3: time.Minute,
		4: 5 * time.Minute, 5: 5 * time.Minute, 50: 5 * time.Minute,
	} {
		if got := core.Backoff(attempts); got != want {
			t.Errorf("Backoff(%d) = %v, want %v", attempts, got, want)
		}
	}
}

func TestATransportErrorRetriesLikeAnyFailure(t *testing.T) {
	o := newOutboxRig(t)
	o.gh.Script = []int{0, 201}
	_ = o.box.Enqueue(entry("p-1", api.PostQueued))
	o.flush()
	if e := o.get("p-1"); e.LastError == "" || e.Delivered || e.Attempts != 1 {
		t.Fatalf("%+v", e)
	}
	o.clock.Advance(5 * time.Second)
	o.flush()
	if !o.get("p-1").Delivered {
		t.Fatal("not delivered on the retry")
	}
}

func TestPendingPostsExpireAfter24Hours(t *testing.T) {
	o := newOutboxRig(t)
	o.gh.Unknown = map[string]bool{hex40("a"): true}
	_ = o.box.Enqueue(entry("p-1", api.PostQueued))
	o.flush()
	o.clock.Advance(23 * time.Hour)
	o.flush()
	if _, ok, _ := o.store.GetOutbox("p-1"); !ok {
		t.Fatal("still inside 24h: the entry must stay")
	}
	calls := o.gh.CallCount()
	o.clock.Advance(time.Hour + time.Second)
	if next := o.flush(); !next.IsZero() {
		t.Fatalf("next=%v", next)
	}
	if _, ok, _ := o.store.GetOutbox("p-1"); ok {
		t.Fatal("after 24h a pending entry is dropped")
	}
	if o.gh.CallCount() != calls {
		t.Fatal("an expired entry must not be posted")
	}
}

func TestFinalPostsNeverExpire(t *testing.T) {
	o := newOutboxRig(t)
	o.gh.Unknown = map[string]bool{hex40("a"): true}
	_ = o.box.Enqueue(entry("p-1", api.PostFinal))
	if e := o.get("p-1"); !e.Expires.IsZero() {
		t.Fatalf("a final entry has no expiry: %v", e.Expires)
	}
	for i := 0; i < 400; i++ { // more than a day of five-minute retries
		o.flush()
		o.clock.Advance(5 * time.Minute)
	}
	if _, ok, _ := o.store.GetOutbox("p-1"); !ok {
		t.Fatal("a final entry must stay until GitHub takes it")
	}
	delete(o.gh.Unknown, hex40("a")) // the push finally lands
	o.flush()
	if !o.get("p-1").Delivered {
		t.Fatal("must be delivered once GitHub knows the sha")
	}
}

func TestPendingEntryGetsATwentyFourHourExpiry(t *testing.T) {
	o := newOutboxRig(t)
	_ = o.box.Enqueue(entry("p-1", api.PostRunning))
	if e := o.get("p-1"); !e.Expires.Equal(epoch.Add(24*time.Hour)) || !e.Created.Equal(epoch) || !e.Due.Equal(epoch) {
		t.Fatalf("%+v", e)
	}
}

func TestEnqueueTwiceWritesOnce(t *testing.T) {
	o := newOutboxRig(t)
	_ = o.box.Enqueue(entry("p-1", api.PostFinal))
	o.flush()
	if err := o.box.Enqueue(entry("p-1", api.PostFinal)); err != nil {
		t.Fatal(err)
	}
	o.flush()
	if o.gh.CallCount() != 1 || !o.get("p-1").Delivered {
		t.Fatalf("a delivered post must not come back: %d calls", o.gh.CallCount())
	}
}

func TestANewerKindReplacesAnUndeliveredOlderOne(t *testing.T) {
	o := newOutboxRig(t)
	_ = o.box.Enqueue(entry("p-q", api.PostQueued))
	_ = o.box.Enqueue(entry("p-r", api.PostRunning))
	if _, ok, _ := o.store.GetOutbox("p-q"); ok {
		t.Fatal("queued was not delivered: running replaces it")
	}
	_ = o.box.Enqueue(entry("p-q2", api.PostQueued))
	if _, ok, _ := o.store.GetOutbox("p-q2"); ok {
		t.Fatal("an older kind must not be written after a newer one")
	}
	_ = o.box.Enqueue(entry("p-f", api.PostFinal))
	o.flush()
	if got := o.gh.Accepted(hex40("a")); len(got) != 1 || got[0].ID != "p-f" {
		t.Fatalf("only the final status may go out: %+v", got)
	}
}

func TestADeliveredOlderPostStaysAsAMarker(t *testing.T) {
	o := newOutboxRig(t)
	_ = o.box.Enqueue(entry("p-q", api.PostQueued))
	o.flush()
	_ = o.box.Enqueue(entry("p-f", api.PostFinal))
	if !o.get("p-q").Delivered {
		t.Fatal("the delivered queued post is kept until the run is done")
	}
	o.flush()
	got := o.gh.Accepted(hex40("a"))
	if len(got) != 2 || got[0].ID != "p-q" || got[1].ID != "p-f" {
		t.Fatalf("%+v", got)
	}
}

func TestANewerRunsPostRetiresAnOlderRunsUndeliveredPosts(t *testing.T) {
	o := newOutboxRig(t)
	o.gh.Unknown = map[string]bool{hex40("a"): true}
	_ = o.box.Enqueue(entry("p-old-run", api.PostRunning))
	old := entry("p-old-final", api.PostFinal)
	old.State = api.PostError
	_ = o.box.Enqueue(old)
	_ = o.box.Enqueue(newerRun(entry("p-new-queued", api.PostQueued))) // the sha was pushed again
	if _, ok, _ := o.store.GetOutbox("p-new-queued"); !ok {
		t.Fatal("a post of a new run must not be dropped because an old run's final post exists")
	}
	got := o.get("p-old-final")
	if !got.Delivered || got.LastError != "replaced by a newer run" {
		t.Fatalf("the old final is retired but kept, so its run can end: %+v", got)
	}
	o.gh.Land(hex40("a"))
	o.flush()
	posts := o.gh.Accepted(hex40("a"))
	if len(posts) != 1 || posts[0].ID != "p-new-queued" {
		t.Fatalf("only the newer run's post goes out: %+v", posts)
	}
	if got := o.box.TakeRetired(); len(got) != 1 || got[0] != "r-1" {
		t.Fatalf("the old run is reported so it can end: %v", got)
	}
	if got := o.box.TakeRetired(); len(got) != 0 {
		t.Fatalf("reported twice: %v", got)
	}
}

// The rule for retiring posts, in one place:
//   - A newer run of the same sha, in the same clone, retires the older run's undelivered posts.
//   - But an older final success is never retired by a newer pending or error: the sha passed.
//   - And a pending or error post of any run is dropped while a final success of the same sha and remote exists.
func TestAnOlderSuccessIsNotRetiredByANewerPendingOrError(t *testing.T) {
	o := newOutboxRig(t)
	o.gh.Unknown = map[string]bool{hex40("a"): true}
	_ = o.box.Enqueue(entry("p-old", api.PostFinal)) // success
	_ = o.box.Enqueue(newerRun(entry("p-pending", api.PostQueued)))
	if o.get("p-old").Delivered {
		t.Fatal("a newer pending must not retire a pass")
	}
	if _, ok, _ := o.store.GetOutbox("p-pending"); ok {
		t.Fatal("a pending over a pass of the same sha is not worth sending")
	}
	newErr := newerRun(entry("p-error", api.PostFinal))
	newErr.State = api.PostError
	_ = o.box.Enqueue(newErr)
	if got := o.get("p-error"); !got.Delivered || got.LastError != "replaced by a newer run" {
		t.Fatalf("an error over a pass is dropped: %+v", got)
	}
	if o.get("p-old").Delivered {
		t.Fatal("a newer error must not retire a pass")
	}
	o.gh.Land(hex40("a"))
	o.flush()
	o.flush()
	got := o.gh.Accepted(hex40("a"))
	if len(got) != 1 || got[0].ID != "p-old" {
		t.Fatalf("only the pass goes out: %+v", got)
	}
	if ids := o.box.TakeRetired(); len(ids) != 1 || ids[0] != "r-2" {
		t.Fatalf("the run whose error was dropped must be able to end: %v", ids)
	}
}

func TestANewerSuccessRetiresAnOlderRunsError(t *testing.T) {
	o := newOutboxRig(t)
	o.gh.Unknown = map[string]bool{hex40("a"): true}
	old := entry("p-old", api.PostFinal)
	old.State = api.PostError
	_ = o.box.Enqueue(old)
	_ = o.box.Enqueue(newerRun(entry("p-new", api.PostFinal))) // success
	if !o.get("p-old").Delivered {
		t.Fatal("the old error must not land after the new success")
	}
}

// Two clones of one GitHub repo have runs of the same sha. A post of one clone never retires a post of the other,
// but an error of either never goes over a pass of the same sha.
func TestRunsOfTwoClonesDoNotRetireEachOther(t *testing.T) {
	o := newOutboxRig(t)
	o.gh.Unknown = map[string]bool{hex40("a"): true}
	first := entry("p-first", api.PostFinal) // a success in clone one
	first.Clone = "/w/alpha/.git"
	_ = o.box.Enqueue(first)

	other := newerRun(entry("p-other-final", api.PostFinal)) // a success in clone two
	other.Clone = "/w/alpha2/.git"
	_ = o.box.Enqueue(other)
	if o.get("p-first").Delivered {
		t.Fatal("clone two's result must not retire clone one's pass")
	}

	pending := newerRun(entry("p-other-pending", api.PostQueued))
	pending.Clone = "/w/alpha2/.git"
	_ = o.box.Enqueue(pending)
	if _, ok, _ := o.store.GetOutbox("p-other-pending"); ok {
		t.Fatal("a pending over a pass of the same sha is dropped")
	}
	if o.get("p-first").Delivered {
		t.Fatal("still undelivered")
	}
}

func TestAnOlderRunsPostWrittenLateIsNeverSent(t *testing.T) {
	o := newOutboxRig(t)
	_ = o.box.Enqueue(newerRun(entry("p-new", api.PostRunning)))
	late := entry("p-old-final", api.PostFinal)
	late.State = api.PostError // a pass would still land: see the test above
	_ = o.box.Enqueue(late)
	o.flush()
	for _, p := range o.gh.Accepted(hex40("a")) {
		if p.ID == "p-old-final" {
			t.Fatal("an older run's final status must not land after a newer run's post")
		}
	}
	if !o.get("p-old-final").Delivered {
		t.Fatal("it is kept as a retired marker")
	}
	if got := o.box.TakeRetired(); len(got) != 1 || got[0] != "r-1" {
		t.Fatalf("%v", got)
	}
}

func TestPostsToOtherRemotesOrShasAreNotRetired(t *testing.T) {
	o := newOutboxRig(t)
	other := newerRun(entry("p-other", api.PostQueued))
	other.Repo = "mirror"
	_ = o.box.Enqueue(entry("p-a", api.PostFinal))
	_ = o.box.Enqueue(other)
	sha := newerRun(entry("p-sha", api.PostQueued))
	sha.Sha = hex40("b")
	_ = o.box.Enqueue(sha)
	if o.get("p-a").Delivered {
		t.Fatal("different remote or sha: nothing to retire")
	}
}

func TestOutboxRemoveAndEntriesTakeTheLock(t *testing.T) {
	o := newOutboxRig(t)
	_ = o.box.Enqueue(entry("p-1", api.PostFinal))
	es, err := o.box.Entries()
	if err != nil || len(es) != 1 {
		t.Fatalf("%v %v", es, err)
	}
	if err := o.box.Remove(func(e api.OutboxEntry) bool { return e.RunID == "r-1" }); err != nil {
		t.Fatal(err)
	}
	if n, _ := o.box.Backlog(); n != 0 {
		t.Fatalf("backlog %d", n)
	}
}

func TestNudgeMakesPostsDueAtOnce(t *testing.T) {
	o := newOutboxRig(t)
	o.gh.Unknown = map[string]bool{hex40("a"): true}
	_ = o.box.Enqueue(entry("p-1", api.PostQueued))
	o.flush() // 422: due in 5s
	delete(o.gh.Unknown, hex40("a"))
	if err := o.box.Nudge(hex40("a")); err != nil {
		t.Fatal(err)
	}
	o.flush()
	if !o.get("p-1").Delivered {
		t.Fatal("the landed nudge must retry now")
	}
}

func TestOnDeliveredFiresOncePerEntry(t *testing.T) {
	o := newOutboxRig(t)
	var got []string
	o.box.OnDelivered = func(e api.OutboxEntry) { got = append(got, e.ID) }
	_ = o.box.Enqueue(entry("p-1", api.PostFinal))
	o.flush()
	o.flush()
	if len(got) != 1 || got[0] != "p-1" {
		t.Fatalf("%v", got)
	}
}

func TestFlushStopsWhenTheContextEnds(t *testing.T) {
	o := newOutboxRig(t)
	_ = o.box.Enqueue(entry("p-1", api.PostFinal))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := o.box.Flush(ctx); err == nil {
		t.Fatal("want the context error")
	}
	if o.gh.CallCount() != 0 {
		t.Fatal("no post after cancel")
	}
}
