package load

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/sched"
)

// fakeGate is the hub's gate on the heavy lane.
type fakeGate struct {
	mu       sync.Mutex
	asked    []string
	released int
	err      error
	hold     chan struct{} // when set, Turn waits for it or for ctx
	waiting  chan struct{} // when set, Turn sends on it once it has told wait and is about to block
	started  []string      // jobs TurnStarted was told about
	leasesAt []int         // the store's leases at each TurnStarted
	leases   func() int    // counts the store's leases, for leasesAt
}

func (g *fakeGate) TurnStarted(job string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.started = append(g.started, job)
	if g.leases != nil {
		g.leasesAt = append(g.leasesAt, g.leases())
	}
}

func (g *fakeGate) Turn(ctx context.Context, job string, wait func(string)) (func(), error) {
	g.mu.Lock()
	g.asked = append(g.asked, job)
	g.mu.Unlock()
	if g.err != nil {
		return nil, g.err
	}
	if g.hold != nil {
		if wait != nil {
			wait("the hub's turn")
		}
		if g.waiting != nil {
			g.waiting <- struct{}{}
		}
		select {
		case <-g.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return func() { g.mu.Lock(); g.released++; g.mu.Unlock() }, nil
}

func (g *fakeGate) state() (asked []string, released int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.asked...), g.released
}

func heavyOne(name string) *config.Job {
	t := true
	return &config.Job{Name: name, Heavy: &t}
}

func gated(t *testing.T, g *fakeGate) *Monitor {
	m := quick(t, newMon(t, oneAtATime, nil))
	m.AdmitAlways, m.NoQueueLimit, m.HeavyGate = true, true, g
	return m
}

// A heavy job asks the gate for its turn and keeps it until the job is done; a light job never asks.
func TestHeavyJobHoldsTheHubTurnUntilDone(t *testing.T) {
	g := &fakeGate{}
	m := gated(t, g)
	light, err := m.Enter(context.Background(), job("unit"), false, nil)
	if err != nil || light == nil {
		t.Fatal(light, err)
	}
	light.Done(JobEnd{OK: true})
	if asked, _ := g.state(); len(asked) != 0 {
		t.Fatalf("a light job asked for the heavy turn: %v", asked)
	}
	s, err := m.Enter(context.Background(), heavyOne("e2e"), false, nil)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	if asked, released := g.state(); len(asked) != 1 || asked[0] != "e2e" || released != 0 {
		t.Fatalf("while the job runs: asked %v, released %d", asked, released)
	}
	s.Done(JobEnd{OK: true})
	if _, released := g.state(); released != 1 {
		t.Errorf("released %d times after Done, want 1", released)
	}
	s.Done(JobEnd{OK: true}) // a second Done must not give the turn back twice
	if _, released := g.state(); released != 1 {
		t.Errorf("released %d times after a second Done, want 1", released)
	}
}

// With no gate a heavy job takes its ticket in the store as it always did: one heavy lease while it runs, none after,
// and the job asks nobody for a turn.
func TestHeavyJobWithoutGateIsUnchanged(t *testing.T) {
	m := quick(t, newMon(t, oneAtATime, nil))
	m.AdmitAlways, m.NoQueueLimit = true, true
	s, err := m.Enter(context.Background(), heavyOne("e2e"), false, nil)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	ls := m.Store.Leases()
	if len(ls) != 1 || ls[0].Job != "e2e" || ls[0].Lane != sched.Heavy {
		t.Fatalf("leases while the job runs: %+v, want one heavy lease for e2e", ls)
	}
	s.Done(JobEnd{OK: true})
	if n := len(m.Store.Leases()); n != 0 {
		t.Errorf("%d leases after Done", n)
	}
}

// The gate hears that the job started once it has its ticket, so the hub counts the turn from then.
func TestHeavyJobTellsTheGateWhenItStarts(t *testing.T) {
	g := &fakeGate{}
	m := gated(t, g)
	g.leases = func() int { return len(m.Store.Leases()) }
	s, err := m.Enter(context.Background(), heavyOne("e2e"), false, nil)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	defer s.Done(JobEnd{OK: true})
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.started) != 1 || g.started[0] != "e2e" || len(g.leasesAt) != 1 || g.leasesAt[0] != 1 {
		t.Errorf("started %v with leases %v, want e2e told once, after the ticket", g.started, g.leasesAt)
	}
}

// The turn comes before the store's ticket: while the hub holds a job back, it takes no place in the machine's line.
func TestHeavyJobWaitsForTheTurnBeforeTheTicket(t *testing.T) {
	g := &fakeGate{hold: make(chan struct{}), waiting: make(chan struct{})}
	m := gated(t, g)
	var why string
	var mu sync.Mutex
	got := make(chan error, 1)
	go func() {
		s, err := m.Enter(context.Background(), heavyOne("e2e"), false, func(w string) { mu.Lock(); why = w; mu.Unlock() })
		if s != nil {
			s.Done(JobEnd{OK: true})
		}
		got <- err
	}()
	select {
	case <-g.waiting: // the gate has told wait and holds the job back
	case <-time.After(5 * time.Second):
		t.Fatal("the job never reached the gate")
	}
	if n := len(m.Store.Leases()); n != 0 {
		t.Errorf("%d leases while the turn was not given", n)
	}
	mu.Lock()
	if why == "" {
		t.Error("the job was not told why it waits")
	}
	mu.Unlock()
	close(g.hold)
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the job never started after its turn")
	}
}

// A cancelled run leaves the gate's line and gets the cancellation back, not a busy machine.
func TestHeavyJobCancelledWhileWaitingForTheTurn(t *testing.T) {
	g := &fakeGate{hold: make(chan struct{}), waiting: make(chan struct{})}
	m := gated(t, g)
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() { _, err := m.Enter(ctx, heavyOne("e2e"), false, nil); got <- err }()
	select {
	case <-g.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the job never reached the gate")
	}
	cancel()
	err := <-got
	if err == nil || IsRefusal(err) || !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want the cancellation", err)
	}
}

// A job that has the turn but is cancelled while it waits for room gives the turn back.
func TestHeavyJobGivesTheTurnBackWhenAdmissionEnds(t *testing.T) {
	g := &fakeGate{}
	m := gated(t, g)
	first, err := m.Enter(context.Background(), job("a"), true, nil) // takes the room
	if err != nil {
		t.Fatal(err)
	}
	defer first.Done(JobEnd{OK: true})
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	waits := make(chan struct{}, 1)
	go func() {
		_, err := m.Enter(ctx, heavyOne("e2e"), true, func(string) {
			select {
			case waits <- struct{}{}:
			default:
			}
		})
		got <- err
	}()
	select {
	case <-waits: // it has the turn and waits for room
	case <-time.After(5 * time.Second):
		t.Fatal("the job never waited for room")
	}
	cancel()
	if err := <-got; err == nil {
		t.Fatal("the cancelled job was admitted")
	}
	if _, released := g.state(); released != 1 {
		t.Errorf("the turn was released %d times, want 1", released)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.started) != 0 {
		t.Errorf("the gate was told %v started for a job that never ran", g.started)
	}
}

// A gate that fails for a reason of its own must not fail the gate of the repo: the job goes on to the store's line.
func TestHeavyJobGateErrorFallsBackToTheStoreLine(t *testing.T) {
	g := &fakeGate{err: errors.New("boom")}
	m := gated(t, g)
	s, err := m.Enter(context.Background(), heavyOne("e2e"), false, nil)
	if err != nil || s == nil {
		t.Fatalf("slot %v err %v", s, err)
	}
	s.Done(JobEnd{OK: true})
}
