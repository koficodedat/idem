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
	}
	for _, c := range cases {
		if got := queuedLine(c.q); got != c.want {
			t.Errorf("got  %q\nwant %q", got, c.want)
		}
	}
}
