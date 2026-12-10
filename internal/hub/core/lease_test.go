package core_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/policy"
)

func repoRef(name string) api.RepoRef {
	return api.RepoRef{CommonDir: "/w/" + name + "/.git", MainDir: "/w/" + name, Name: name}
}

func heavyReq(cmd, version string) api.LeaseRequest {
	return api.LeaseRequest{Command: cmd, Cwd: "/w/x", Class: api.LeaseHeavy, PID: 4242, Version: version}
}

func isReady(l *core.Lease) bool {
	select {
	case <-l.Ready():
		return true
	default:
		return false
	}
}

// priorTurn gives repo a heavy turn through a lease that is closed at once, so its last turn is on the books and older
// than what follows.
func (g *gateRig) priorTurn(repo string) {
	g.t.Helper()
	l := g.eng.OpenLease(heavyReq("lock earlier", "0.5.0"), repoRef(repo))
	if !isReady(l) {
		g.t.Fatal("the prior turn was not granted")
	}
	l.Close()
	g.clock.Advance(time.Second)
}

func (g *gateRig) leaseWaiting(n int) {
	g.t.Helper()
	g.until("leases waiting for the turn", func() bool { _, w := g.eng.HeavyLane(); return len(w) >= n })
}

func TestHeavyLeaseIsGrantedAtOnceWhenTheLaneIsFree(t *testing.T) {
	g := newGateRig(t, fairSet)
	l := g.eng.OpenLease(heavyReq("lock e2e: make", "0.5.0"), repoRef("alpha"))
	defer l.Close()
	if !isReady(l) {
		t.Fatal("a heavy lease on a free lane was not granted")
	}
	if got := l.Info(); got.State != api.LeaseGranted || got.Granted.IsZero() || got.Repo != "alpha" {
		t.Errorf("info %+v", got)
	}
	if holders, _ := g.eng.HeavyLane(); len(holders) != 1 {
		t.Errorf("holders %v: a heavy lease takes the lane", holders)
	}
}

func TestClosingALeaseFreesTheLaneAndIsRepeatable(t *testing.T) {
	g := newGateRig(t, fairSet)
	l := g.eng.OpenLease(heavyReq("lock e2e: make", "0.5.0"), repoRef("alpha"))
	g.submit(sub("x", "bx", "x"))
	g.leaseWaiting(1)
	if len(g.w.granted()) != 0 {
		t.Fatal("a run got the turn while a lease held the lane")
	}
	l.Close()
	l.Close()
	g.grantedIs("x")
	g.w.let("x")
	if got := g.eng.Leases(); len(got.Leases) != 0 {
		t.Errorf("a closed lease is still listed: %+v", got.Leases)
	}
}

// The lease and the hub's runs share one order: after alpha had the lane, beta's lease goes before alpha's next run.
func TestHeavyLeaseIsOrderedWithRunsByFairShare(t *testing.T) {
	g := newGateRig(t, fairSet)
	g.priorTurn("beta") // beta's last turn is older than alpha's
	g.submit(sub("x", "bx", "x"))
	g.grantedIs("x")
	g.submit(sub("a2", "b2", "a2"))
	g.waitingFor(1)
	l := g.eng.OpenLease(heavyReq("lock e2e: make", "0.5.0"), repoRef("beta"))
	defer l.Close()
	if isReady(l) {
		t.Fatal("a lease was granted while a run held the lane")
	}
	if got := l.Info(); got.State != api.LeaseQueued || got.Place != 1 {
		t.Errorf("the lease should be queued at place 1, got %+v", got)
	}
	g.w.let("x")
	select {
	case <-l.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("the lease did not get the turn before alpha's second run")
	}
	if len(g.w.granted()) != 1 {
		t.Errorf("a run got the turn with the lease holding it: %v", g.w.granted())
	}
	l.Close()
	g.grantedIs("x", "a2")
	g.w.let("a2")
}

// The places shown to a run and to a lease come from the order the turns are given in: a lease queued ahead of a run
// counts in the run's place, and the run's place counts the lease.
func TestRunPlaceCountsAQueuedLeaseAheadOfIt(t *testing.T) {
	g := newGateRig(t, fairSet)
	g.priorTurn("beta")
	x := g.submit(sub("x", "bx", "x"))
	g.grantedIs("x")
	a2 := g.submit(sub("a2", "b2", "a2"))
	g.waitingFor(1)
	l := g.eng.OpenLease(heavyReq("lock e2e", "0.5.0"), repoRef("beta")) // alpha had the last turn: beta's lease is next
	defer l.Close()
	if got := l.Info().Place; got != 1 {
		t.Errorf("the lease's place is %d, want 1", got)
	}
	if got := g.eng.Place(a2.ID); got != 2 {
		t.Errorf("run a2's place is %d, want 2 (the lease goes first)", got)
	}
	queued, place, _ := g.eng.Queue()
	if place[a2.ID] != 2 {
		t.Errorf("Queue says place %v for a2 (queued %d), want 2", place, len(queued))
	}
	g.w.let("x")
	<-l.Ready()
	if got := g.eng.Place(a2.ID); got != 1 {
		t.Errorf("with the lease holding the lane a2's place is %d, want 1", got)
	}
	_ = x
}

// The expected wait of a run is not guessed while a lease holds or waits for the lane: its time is unknown.
func TestNoExpectedWaitWhileALeaseHoldsTheLane(t *testing.T) {
	r := fairRig(t, 1, alphaHistory)
	r.submit(branchSub("s1"))
	s2 := r.submit(branchSub("s2"))
	if _, _, wait := r.eng.Queue(); len(wait) == 0 {
		t.Fatal("the rig shows no expected wait even without a lease")
	}
	l := r.eng.OpenLease(heavyReq("lock e2e", "0.5.0"), repoRef("beta"))
	defer l.Close()
	if _, _, wait := r.eng.Queue(); len(wait) != 0 {
		t.Errorf("waits %v shown for run %s with a lease on the lane", wait, s2.ID)
	}
}

// A repo that just held a lease goes behind another repo's waiting run.
func TestLeaseCountsAsTheReposLastTurn(t *testing.T) {
	g := newGateRig(t, fairSet)
	l := g.eng.OpenLease(heavyReq("lock e2e: make", "0.5.0"), repoRef("alpha"))
	g.clock.Advance(time.Second)
	g.submit(sub("a1", "ba", "a1"))
	g.submit(inRepo("beta", sub("b1", "bb", "b1")))
	g.waitingFor(2)
	l.Close()
	g.grantedIs("b1")
	g.w.let("b1")
	g.grantedIs("b1", "a1")
	g.w.let("a1")
}

func TestLightLeaseWaitsForNothingAndTakesNoLane(t *testing.T) {
	g := newGateRig(t, fairSet)
	g.submit(sub("x", "bx", "x"))
	g.grantedIs("x")
	req := heavyReq("lock docs: make", "0.5.0")
	req.Class = api.LeaseLight
	l := g.eng.OpenLease(req, repoRef("beta"))
	defer l.Close()
	if !isReady(l) {
		t.Fatal("a light lease waited")
	}
	holders, _ := g.eng.HeavyLane()
	if len(holders) != 1 {
		t.Errorf("a light lease took a place on the heavy lane: %v", holders)
	}
	if got := g.eng.Leases().Leases; len(got) != 1 || got[0].Class != api.LeaseLight {
		t.Errorf("leases %+v", got)
	}
	g.w.let("x")
}

// With policy fifo the hub has no heavy lane to order: a lease is recorded and granted at once, and the holder's own
// scheduler files keep the order. (`scheduler: off` is not such a case: the hub has its lane in every mode.)
func TestLeaseOnAHubWithoutALaneIsGrantedAtOnce(t *testing.T) {
	for name, set := range map[string]policy.Settings{
		"fifo": {Cap: 6},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateRig(t, set)
			a := g.eng.OpenLease(heavyReq("lock a: make", "0.5.0"), repoRef("alpha"))
			b := g.eng.OpenLease(heavyReq("lock b: make", "0.5.0"), repoRef("alpha"))
			defer a.Close()
			defer b.Close()
			if !isReady(a) || !isReady(b) {
				t.Error("a lease waited on a hub with no heavy lane")
			}
			if n := len(g.eng.Leases().Leases); n != 2 {
				t.Errorf("%d leases listed, want 2", n)
			}
		})
	}
}

// The number of open leases is bounded: the hub refuses the next one with an error the client answers by using the files.
func TestOpenLeasesAreCapped(t *testing.T) {
	g := newGateRig(t, fairSet)
	var open []*core.Lease
	for i := 0; i < core.MaxLeases; i++ {
		l, err := g.eng.AcquireLease(lightReq(), repoRef("alpha"))
		if err != nil {
			t.Fatalf("lease %d: %v", i, err)
		}
		open = append(open, l)
	}
	if _, err := g.eng.AcquireLease(lightReq(), repoRef("alpha")); !errors.Is(err, core.ErrTooManyLeases) {
		t.Fatalf("the lease past the cap: %v", err)
	}
	open[0].Close()
	l, err := g.eng.AcquireLease(lightReq(), repoRef("alpha"))
	if err != nil {
		t.Fatalf("after one was freed: %v", err)
	}
	l.Close()
	for _, o := range open[1:] {
		o.Close()
	}
}

func lightReq() api.LeaseRequest {
	return api.LeaseRequest{Command: "lock x", Cwd: "/w/x", Class: api.LeaseLight, Version: "0.5.0"}
}

// What the hub remembers about who asked is bounded, however many repos and versions come.
func TestWhatTheHubRemembersOfLeasesIsBounded(t *testing.T) {
	g := newGateRig(t, fairSet)
	for i := 0; i < 3*core.MaxTracked; i++ {
		req := heavyReq("lock x", fmt.Sprintf("0.%d.0", i))
		g.eng.OpenLease(req, api.RepoRef{CommonDir: fmt.Sprintf("/w/r%d/.git", i), Name: "r"}).Close()
		g.clock.Advance(time.Second)
	}
	got := g.eng.Leases()
	if len(got.Seen) > core.MaxTracked {
		t.Errorf("%d versions remembered, cap %d", len(got.Seen), core.MaxTracked)
	}
	if n := g.eng.TrackedRepos(); n > core.MaxTracked {
		t.Errorf("%d repos remembered, cap %d", n, core.MaxTracked)
	}
}

// Entries older than the window are forgotten, so a long-running hub does not keep every directory it ever saw.
func TestOldLeaseHistoryIsForgotten(t *testing.T) {
	g := newGateRig(t, fairSet)
	g.eng.OpenLease(heavyReq("lock x", "0.4.0"), repoRef("alpha")).Close()
	g.clock.Advance(15 * 24 * time.Hour)
	g.eng.OpenLease(heavyReq("lock x", "0.5.0"), repoRef("beta")).Close()
	for _, s := range g.eng.Leases().Seen {
		if s.Version == "0.4.0" {
			t.Errorf("a version last seen 15 days ago is still counted: %+v", s)
		}
	}
	if n := g.eng.TrackedRepos(); n != 1 {
		t.Errorf("%d repos remembered, want only the one seen today", n)
	}
}

// A directory the hub has never seen does not jump ahead of a repo that just had a turn: it counts as having had its turn
// when it first asked. Someone who asks from a new directory each time gets no better place for it.
func TestANewDirectoryDoesNotJumpTheLine(t *testing.T) {
	g := newGateRig(t, fairSet)
	g.submit(sub("x", "bx", "x"))
	g.grantedIs("x")
	g.submit(sub("a2", "b2", "a2"))
	g.waitingFor(1)
	l := g.eng.OpenLease(heavyReq("lock e2e", "0.5.0"), repoRef("fresh"))
	defer l.Close()
	if got := l.Info().Place; got != 2 {
		t.Errorf("the lease from a new directory is at place %d, want 2: alpha's waiting run had its last turn earlier", got)
	}
	g.w.let("x")
	g.grantedIs("x", "a2")
	g.w.let("a2")
}

func TestLeasesListHolderInfoAndCountVersions(t *testing.T) {
	g := newGateRig(t, fairSet)
	a := g.eng.OpenLease(heavyReq("lock a: make", "0.4.0"), repoRef("alpha"))
	a.Close()
	b := g.eng.OpenLease(heavyReq("lock b: make", "0.5.0"), repoRef("beta"))
	c := g.eng.OpenLease(api.LeaseRequest{Command: "run --native: unit", Cwd: "/w/x", Class: api.LeaseLight, Version: "0.5.0"}, repoRef("beta"))
	defer b.Close()
	defer c.Close()
	got := g.eng.Leases()
	if len(got.Leases) != 2 || got.Leases[0].Command != "lock b: make" || got.Leases[0].Version != "0.5.0" || got.Leases[0].PID != 4242 {
		t.Errorf("leases %+v", got.Leases)
	}
	counts := map[string]int{}
	for _, s := range got.Seen {
		counts[s.Version] = s.Count
	}
	if counts["0.4.0"] != 1 || counts["0.5.0"] != 2 {
		t.Errorf("seen %+v", got.Seen)
	}
	if got.Since.IsZero() {
		t.Error("the list does not say when its counts began")
	}
}
