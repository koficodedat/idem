package policy

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

var fair = Settings{Fair: true}

func runIDs(rs []api.Run) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.ID
	}
	return out
}

// turn marks that the repo had a heavy turn at the given minute after t0.
func turn(min int) func(*api.Run) {
	return func(r *api.Run) { r.HeavyAt = t0.Add(time.Duration(min) * time.Minute) }
}

func TestFairOrderTable(t *testing.T) {
	now := t0.Add(5 * time.Minute)
	tests := []struct {
		name string
		runs []api.Run
		set  Settings
		want []string
	}{
		{
			name: "fifo is the slice 1 order: held first, then oldest",
			runs: []api.Run{mk("a1", 1, repo("A")), mk("a2", 2, repo("A")), mk("b1", 3, repo("B")), mk("h", 4, repo("B"), class(api.ClassHeld))},
			set:  Settings{},
			want: []string{"h", "a1", "a2", "b1"},
		},
		{
			name: "fair share: the repo whose last turn is oldest goes next",
			runs: []api.Run{
				mk("old", 0, repo("A"), state(api.StateDone), turn(3)),  // A had a turn at minute 3
				mk("oldb", 0, repo("B"), state(api.StateDone), turn(1)), // B at minute 1
				mk("a1", 1, repo("A")), mk("a2", 2, repo("A")), mk("b1", 3, repo("B")), mk("b2", 4, repo("B")),
			},
			set:  fair,
			want: []string{"b1", "a1", "b2", "a2"},
		},
		{
			name: "fair share: a repo that never had a turn goes before one that did",
			runs: []api.Run{
				mk("old", 0, repo("A"), state(api.StateDone), turn(3)),
				mk("a1", 1, repo("A")), mk("c1", 9, repo("C")),
			},
			set:  fair,
			want: []string{"c1", "a1"},
		},
		{
			name: "fair share: FIFO inside a repo, and a flood does not push other repos back",
			runs: []api.Run{
				mk("a1", 1, repo("A")), mk("a2", 2, repo("A")), mk("a3", 3, repo("A")), mk("a4", 4, repo("A")),
				mk("b1", 5, repo("B")),
			},
			set:  fair,
			want: []string{"a1", "b1", "a2", "a3", "a4"},
		},
		{
			name: "held before reuse before normal",
			runs: []api.Run{
				mk("n", 1, repo("A")), mk("r", 2, repo("B"), class(api.ClassReuse)),
				mk("h", 3, repo("C"), class(api.ClassHeld)), mk("d", 4, repo("D"), defaultBranch()),
			},
			set:  fair,
			want: []string{"h", "d", "r", "n"},
		},
		{
			name: "aging: a normal run queued past the limit goes ahead of fair share",
			runs: []api.Run{
				mk("old", 0, repo("B"), state(api.StateDone), turn(1)),
				mk("oldA", 0, repo("A"), state(api.StateDone), turn(4)),
				// A's run has waited since t0; now is t0+5m, aging 4m: aged. B's run is fresh and B is due first.
				mk("a1", 0, repo("A")),
				mk("b1", 4*60+50, repo("B")),
			},
			set:  Settings{Fair: true, Aging: 4 * time.Minute},
			want: []string{"a1", "b1"},
		},
		{
			name: "aging does not pass held or reuse",
			runs: []api.Run{
				mk("a1", 0, repo("A")), mk("r", 280, repo("B"), class(api.ClassReuse)), mk("h", 290, repo("C"), class(api.ClassHeld)),
			},
			set:  Settings{Fair: true, Aging: time.Minute},
			want: []string{"h", "r", "a1"},
		},
		{
			name: "aged runs go oldest first, across repos",
			runs: []api.Run{
				mk("b1", 0, repo("B")), mk("a1", 10, repo("A")), mk("a2", 20, repo("A")),
			},
			set:  Settings{Fair: true, Aging: time.Minute},
			want: []string{"b1", "a1", "a2"},
		},
		{
			name: "default aging is 30 minutes",
			runs: []api.Run{
				mk("old", 0, repo("B"), state(api.StateDone), turn(1)),
				mk("oldA", 0, repo("A"), state(api.StateDone), turn(4)),
				mk("a1", -31*60, repo("A")), mk("b1", 1, repo("B")),
			},
			set:  fair,
			want: []string{"a1", "b1"},
		},
		{
			name: "attached and active runs are not in the order",
			runs: []api.Run{mk("a1", 1), mk("a2", 2, attached("a1")), mk("a3", 3, state(api.StateRunning))},
			set:  fair,
			want: []string{"a1"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := runIDs(OrderAt(tc.runs, tc.set, now)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("order %v, want %v", got, tc.want)
			}
		})
	}
}

// A zero Settings is the slice 1 rollback: Order and OrderAt agree, whatever the runs.
func TestFIFOSettingsMatchSlice1Order(t *testing.T) {
	runs := []api.Run{
		mk("a1", 3, repo("A")), mk("b1", 1, repo("B")), mk("h", 9, class(api.ClassHeld)), mk("r", 2, class(api.ClassReuse), repo("C")),
	}
	if got, want := runIDs(OrderAt(runs, Settings{}, t0.Add(time.Hour))), runIDs(Order(runs)); !reflect.DeepEqual(got, want) {
		t.Errorf("OrderAt %v, Order %v", got, want)
	}
}

func TestNextTurnPicksInPolicyOrder(t *testing.T) {
	now := t0.Add(5 * time.Minute)
	runs := []api.Run{
		mk("done", 0, repo("A"), state(api.StateDone), turn(3)),
		mk("a1", 1, repo("A"), state(api.StatePreparing)),
		mk("b1", 2, repo("B"), state(api.StateRunning)),
		mk("b2", 3, repo("B"), state(api.StateRunning)),
	}
	if id, ok := NextTurn(runs, []string{"a1", "b1", "b2"}, fair, now); !ok || id != "b1" {
		t.Errorf("next %q %v, want b1 (A had the last turn, FIFO inside B)", id, ok)
	}
	if id, ok := NextTurn(runs, []string{"a1", "b1", "b2"}, Settings{}, now); !ok || id != "a1" {
		t.Errorf("fifo next %q %v, want a1 (oldest)", id, ok)
	}
	if _, ok := NextTurn(runs, nil, fair, now); ok {
		t.Error("a turn was given with nobody waiting")
	}
	if _, ok := NextTurn(runs, []string{"gone"}, fair, now); ok {
		t.Error("a turn was given to a run that is not there")
	}
	held := append(runs, mk("h", 9, repo("C"), state(api.StateRunning), class(api.ClassHeld)))
	if id, _ := NextTurn(held, []string{"a1", "b1", "h"}, fair, now); id != "h" {
		t.Errorf("next %q, want the held run", id)
	}
}

func TestLineCountsTheRunsWaitingForTheTurnAndTheQueue(t *testing.T) {
	now := t0.Add(5 * time.Minute)
	runs := []api.Run{
		mk("w", 1, repo("A"), state(api.StatePreparing)), // asked for the heavy turn
		mk("p", 2, repo("B"), state(api.StatePreparing)), // still pulling its image: not in line
		mk("q1", 3, repo("B")), mk("q2", 4, repo("A")), mk("att", 5, repo("B"), attached("q1")),
	}
	line := Line(runs, []string{"w"}, fair, now)
	if got, want := runIDs(line), []string{"w", "q1", "q2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("line %v, want %v", got, want)
	}
	pl := Places(runs, line)
	if pl["w"] != 1 || pl["q1"] != 2 || pl["q2"] != 3 || pl["att"] != 2 || pl["p"] != 0 {
		t.Errorf("places %v", pl)
	}
}

// --- properties (plan 12.2) ---

// heavySim is one heavy slot with N repos submitting for a long time. Every turn it asks NextTurn among the runs
// that wait and checks the rules.
type heavySim struct {
	t      *testing.T
	rng    *rand.Rand
	set    Settings
	now    time.Time
	runs   []api.Run
	n      int
	nRepos int
}

func (s *heavySim) submit(repoIdx int, c api.Class) {
	s.n++
	r := mk(fmt.Sprintf("r%03d", s.n), 0, repo(fmt.Sprintf("/w/%d/.git", repoIdx)), class(c))
	r.Submitted = s.now
	s.now = s.now.Add(time.Second)
	s.runs = append(s.runs, r)
}

func (s *heavySim) waiting() []string {
	var w []string
	for _, r := range s.runs {
		if r.State == api.StatePreparing {
			w = append(w, r.ID)
		}
	}
	return w
}

// turnOnce gives the slot to the next run, checks the rules and lets the job last a random time.
func (s *heavySim) turnOnce() api.Run {
	s.t.Helper()
	w := s.waiting()
	id, ok := NextTurn(s.runs, w, s.set, s.now)
	if !ok {
		s.t.Fatal("nobody got the turn although runs wait")
	}
	var got api.Run
	for i := range s.runs {
		if s.runs[i].ID == id {
			got = s.runs[i]
			s.runs[i].HeavyAt = s.now
			s.runs[i].State = api.StateDone
		}
	}
	for _, r := range s.runs {
		if r.State != api.StatePreparing {
			continue
		}
		// Held never waits behind another class; reuse never behind normal; FIFO within a repo and class.
		if rank(r) < rank(got) {
			s.t.Fatalf("%s (%s) waited behind %s (%s)", r.ID, r.Class, got.ID, got.Class)
		}
		if r.Repo.CommonDir == got.Repo.CommonDir && rank(r) == rank(got) && older(r, got) {
			s.t.Fatalf("%s overtook the older %s of its own repo", got.ID, r.ID)
		}
	}
	s.now = s.now.Add(time.Duration(1+s.rng.IntN(8)) * time.Minute)
	return got
}

func rank(r api.Run) int {
	switch {
	case isHeld(r):
		return 0
	case r.Class == api.ClassReuse:
		return 1
	}
	return 2
}

func TestHeavyTurnRulesHoldForRandomArrivals(t *testing.T) {
	for seed := uint64(1); seed <= 60; seed++ {
		s := &heavySim{t: t, rng: rand.New(rand.NewPCG(seed, 7)), set: fair, now: t0, nRepos: 2 + int(seed%4)}
		for round := 0; round < 80; round++ {
			for k := 0; k < s.rng.IntN(3); k++ {
				c := api.ClassNormal
				switch s.rng.IntN(12) {
				case 0:
					c = api.ClassHeld
				case 1:
					c = api.ClassReuse
				}
				s.submit(s.rng.IntN(s.nRepos), c)
				s.runs[len(s.runs)-1].State = api.StatePreparing
			}
			if len(s.waiting()) > 0 {
				s.turnOnce()
			}
		}
	}
}

// No starvation: with N repos each always having a run waiting, a normal run that is first in its repo gets a turn
// after at most N-1 turns of other repos; and any normal run waits at most (runs ahead in its repo + 1) * N turns.
func TestNoStarvationAmongRepos(t *testing.T) {
	for n := 2; n <= 6; n++ {
		s := &heavySim{t: t, rng: rand.New(rand.NewPCG(uint64(n), 1)), set: Settings{Fair: true, Aging: 1000 * time.Hour}, now: t0, nRepos: n}
		waited := map[string]int{} // turns each run has waited
		ahead := map[string]int{}  // runs of its repo in line when it arrived
		for round := 0; round < 120; round++ {
			// The flooding repo 0 sends two runs a turn; every other repo sends one every turn.
			for repoIdx := 0; repoIdx < n; repoIdx++ {
				for k := 0; k < 1+b2i(repoIdx == 0); k++ {
					queued := 0
					for _, r := range s.runs {
						if r.State == api.StatePreparing && r.Repo.CommonDir == fmt.Sprintf("/w/%d/.git", repoIdx) {
							queued++
						}
					}
					s.submit(repoIdx, api.ClassNormal)
					last := &s.runs[len(s.runs)-1]
					last.State = api.StatePreparing
					ahead[last.ID] = queued
				}
			}
			got := s.turnOnce()
			for _, r := range s.runs {
				if r.State == api.StatePreparing {
					waited[r.ID]++
					if limit := (ahead[r.ID] + 1) * n; waited[r.ID] > limit {
						t.Fatalf("n=%d: %s waited %d turns, limit %d (%d runs of its repo ahead), last turn to %s",
							n, r.ID, waited[r.ID], limit, ahead[r.ID], got.ID)
					}
				}
			}
		}
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Aging bounds the wait whatever the other repos do: a run that has waited past the limit is the next normal run.
func TestAgedRunIsNextNormalRun(t *testing.T) {
	for seed := uint64(1); seed <= 30; seed++ {
		rng := rand.New(rand.NewPCG(seed, 3))
		now := t0.Add(2 * time.Hour)
		aging := 30 * time.Minute
		var runs []api.Run
		for i := 0; i < 12; i++ {
			r := mk(fmt.Sprintf("n%02d", i), 0, repo(fmt.Sprintf("/w/%d/.git", rng.IntN(4))))
			r.Submitted = now.Add(-time.Duration(rng.IntN(120)) * time.Minute)
			if i%5 == 0 {
				r.HeavyAt = now.Add(-time.Duration(rng.IntN(100)) * time.Minute)
			}
			runs = append(runs, r)
		}
		order := OrderAt(runs, Settings{Fair: true, Aging: aging}, now)
		seenFresh := false
		for _, r := range order {
			aged := now.Sub(r.Submitted) >= aging
			if !aged {
				seenFresh = true
			} else if seenFresh {
				t.Fatalf("seed %d: aged run %s is behind a fresh one in %v", seed, r.ID, runIDs(order))
			}
		}
	}
}
