package cli

import (
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/load"
)

// Two commits of a repo can wait for the same reason: each status line names its job and commit, and its position
// unless the reason already gives it.
func TestQueuedLineNamesTheJobAndCommit(t *testing.T) {
	since := time.Now()
	cases := []struct {
		q    load.WaiterView
		want string
	}{
		{load.WaiterView{Position: 1, Repo: "alpha", Sha: "1111111aaaa", Job: "unit", Since: since, Why: "host cpu: 1.4 cores free, needs at least 2.3 (asks 9.0)"},
			"queued: alpha unit @ 1111111, position 1: host cpu: 1.4 cores free, needs at least 2.3 (asks 9.0) (idem load shows who has it)"},
		{load.WaiterView{Position: 2, Repo: "alpha", Sha: "2222222bbbb", Job: "unit", Since: since, Why: "queued behind beta e2e @ 3f1c2ab (2m10s), position 2"},
			"queued: alpha unit @ 2222222: queued behind beta e2e @ 3f1c2ab (2m10s), position 2 (idem load shows who has it)"},
		{load.WaiterView{Position: 3, Repo: "alpha", Sha: "3333333cccc", Since: since},
			"queued: alpha @ 3333333 is waiting for the machine, position 3 (idem load shows who has it)"},
		// The heavy lane's note already gives the position: it is not printed twice.
		{load.WaiterView{Position: 4, Lane: "heavy", LanePosition: 2, Repo: "alpha", Sha: "4444444dddd", Job: "e2e", Since: since,
			Why: "queued for the heavy lane behind beta e2e @ 3f1c2ab, position 2"},
			"queued: alpha e2e @ 4444444: queued for the heavy lane behind beta e2e @ 3f1c2ab, position 2 (idem load shows who has it)"},
		// Held back for the other lane's oversized head: no position in the note, so the lane position is given.
		{load.WaiterView{Position: 3, Lane: "heavy", LanePosition: 1, Repo: "alpha", Sha: "5555555eeee", Job: "e2e", Since: since,
			Why: "waiting for beta e2e @ 3f1c2ab to run alone: its memory ask is over the ceiling"},
			"queued: alpha e2e @ 5555555, heavy lane position 1: waiting for beta e2e @ 3f1c2ab to run alone: its memory ask is over the ceiling (idem load shows who has it)"},
		{load.WaiterView{Position: 2, Lane: "heavy", LanePosition: 2, Repo: "alpha", Sha: "6666666ffff", Since: since},
			"queued: alpha @ 6666666 is waiting for the machine, heavy lane position 2 (idem load shows who has it)"},
		// A waiter with no commit (`idem lock`) prints no " @ ".
		{load.WaiterView{Position: 1, Repo: "alpha", Job: "h2", Since: since},
			"queued: alpha h2 is waiting for the machine, position 1 (idem load shows who has it)"},
	}
	for _, c := range cases {
		if got := queuedLine(c.q); got != c.want {
			t.Errorf("got  %q\nwant %q", got, c.want)
		}
	}
}
