package core_test

import (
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

// With policy fifo or scheduler off the hub has no heavy lane to order: a lease is recorded and granted at once, and the
// holder's own scheduler files keep the order.
func TestLeaseOnAHubWithoutALaneIsGrantedAtOnce(t *testing.T) {
	for name, set := range map[string]policy.Settings{
		"fifo": {Cap: 6},
		"off":  {Cap: 6, Fair: true, NoGate: true},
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
