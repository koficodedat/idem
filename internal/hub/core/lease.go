package core

import (
	"fmt"
	"sort"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// Leases (plan 12.1, slice 3). A host command (`idem lock`, `idem run --native`) holds a lease while its connection to the
// hub is open. A heavy lease takes a turn on the same heavy lane the hub's own runs use, and the turn is given in the
// same policy order: the lease counts as a normal run of its repo, asked at the time it asked. A light lease waits for
// nothing and is only recorded. The holder still takes its ticket and lease in the scheduler's files, so the machine
// stays counted for every idem on it, old or new; only the order of the heavy lane moves to the hub.
//
// Leases are not durable. A hub that restarts has none, and the holders ask again (see internal/hub/lease).

// Lease is one open lease. Close gives it back.
type Lease struct {
	e       *Engine
	id      string
	repoDir string
	repo    string
	turn    *heavyTurn    // the heavy lane turn; nil for a lease that does not wait for one
	ready   chan struct{} // closed once granted
	closed  bool          // guarded by e.mu
	info    api.Lease     // the request and its times; State and Place are worked out when asked
}

// leaseBook is the engine's leases, oldest first, and what the hub has seen of them.
type leaseBook struct {
	seq   int
	open  []*Lease
	seen  map[string]*api.LeaseSeen
	since time.Time
	last  map[string]time.Time // repo dir → when one of its leases last got the heavy lane
}

// OpenLease registers a lease for a holder in repo and returns it at once. A heavy lease on a hub with a heavy lane
// waits for its turn: Ready is closed when it has it. Any other lease is granted now.
func (e *Engine) OpenLease(req api.LeaseRequest, repo api.RepoRef) *Lease {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	b := &e.leases
	b.seq++
	l := &Lease{e: e, id: fmt.Sprintf("l-%s-%d", now.UTC().Format("150405"), b.seq), repoDir: repo.CommonDir, repo: repo.Name,
		ready: make(chan struct{})}
	l.info = api.Lease{ID: l.id, Command: req.Command, Cwd: req.Cwd, Repo: repo.Name, RepoDir: repo.CommonDir, Class: req.Class,
		Mem: req.Mem, PID: req.PID, Version: req.Version, State: api.LeaseQueued, Asked: now}
	v := req.Version
	if v == "" {
		v = "unknown"
	}
	if b.seen[v] == nil {
		b.seen[v] = &api.LeaseSeen{Version: v}
	}
	b.seen[v].Count++
	b.seen[v].Last = now
	b.open = append(b.open, l)
	if req.Class == api.LeaseHeavy && e.laneOn() {
		// started is true: the repo's last turn is counted from the grant, there is no run to stamp it on.
		l.turn = &heavyTurn{runID: l.id, job: req.Command, ready: make(chan struct{}), started: true, lease: l}
		l.ready = l.turn.ready
		e.gate.waiters = append(e.gate.waiters, l.turn)
		e.grantNext()
		e.report(e.refreshLine("")) // a waiting run's place moved
		return l
	}
	l.info.State, l.info.Granted = api.LeaseGranted, now
	close(l.ready)
	return l
}

// Ready is closed when the lease is granted.
func (l *Lease) Ready() <-chan struct{} { return l.ready }

// Info is the lease as it stands: granted, or queued with its place in line.
func (l *Lease) Info() api.Lease {
	e := l.e
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.leaseInfo(l, nil)
}

// Close gives the lease back: a held turn goes to the next in line, a wish still waiting is dropped. It is safe to call
// more than once.
func (l *Lease) Close() {
	e := l.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if l.closed {
		return
	}
	l.closed = true
	for i, o := range e.leases.open {
		if o == l {
			e.leases.open = append(e.leases.open[:i], e.leases.open[i+1:]...)
			break
		}
	}
	if l.turn != nil {
		e.finishTurn(l.turn)
	}
}

// Leases lists the open leases, oldest first, with the counts of who asked since the hub started.
func (e *Engine) Leases() api.LeaseList {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := api.LeaseList{Proto: api.Proto, Leases: []api.Lease{}, Since: e.leases.since}
	var line []api.Run
	if len(e.leases.open) > 0 {
		line = e.leaseLine()
	}
	for _, l := range e.leases.open {
		out.Leases = append(out.Leases, e.leaseInfo(l, line))
	}
	for _, s := range e.leases.seen {
		out.Seen = append(out.Seen, *s)
	}
	sort.Slice(out.Seen, func(i, j int) bool { return out.Seen[i].Version < out.Seen[j].Version })
	return out
}

// leaseInfo fills State, Granted and Place. line is the heavy line when the caller has it already. The caller holds the
// lock.
func (e *Engine) leaseInfo(l *Lease, line []api.Run) api.Lease {
	in := l.info
	if l.turn == nil {
		return in
	}
	if l.turn.granted {
		in.State, in.Granted = api.LeaseGranted, l.turn.since
		return in
	}
	if line == nil {
		line = e.leaseLine()
	}
	for i, r := range line {
		if r.ID == l.id {
			in.Place = i + 1
		}
	}
	return in
}

// leaseLine is the heavy line with the waiting leases in it.
func (e *Engine) leaseLine() []api.Run {
	runs := e.turnRuns()
	return policy.Line(runs, e.waitingRuns(), e.o.Settings, e.now())
}

// turnRuns is the runs as the heavy order reads them: the books, a stand-in for each lease that waits, and a stand-in
// for each repo's last lease turn. Both stand-ins exist only for the order. The caller holds the lock.
func (e *Engine) turnRuns() []api.Run {
	runs := e.laneRuns()
	for _, l := range e.leases.open {
		if l.turn != nil && !l.turn.granted {
			runs = append(runs, api.Run{ID: l.id, Repo: api.RepoRef{CommonDir: l.repoDir, Name: l.repo}, State: api.StatePreparing,
				Class: api.ClassNormal, Submitted: l.info.Asked})
		}
	}
	for dir, at := range e.leases.last {
		runs = append(runs, api.Run{ID: "lease-last:" + dir, Repo: api.RepoRef{CommonDir: dir}, State: api.StateDone, HeavyAt: at})
	}
	return runs
}
