package app

import (
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/runner"
)

// The pre-push footer for a run that tested nothing says what to do next: a clock stop asks to push again when the
// machine is quieter; a job the hang rule stopped with the network on asks to raise `hang:` if it waits on purpose
// (design §4.8.6).
func TestSlowFooter(t *testing.T) {
	for _, c := range []struct {
		name string
		e    *runner.SlowError
		want string
	}{
		{"timeout", &runner.SlowError{Jobs: []runner.JobResult{{Name: "e2e", Stop: runner.StopTimeout, Limit: time.Minute, Ran: time.Minute}}},
			"idem: not tested: too slow on this machine: e2e reached its 1m0s timeout, ran 1m0s, CPU use unknown; nothing was recorded or posted, " +
				"and the push is cancelled. Push again when the machine is quieter; if it stops on a quiet machine too, it may be hung: see its log"},
		{"no progress", &runner.SlowError{Jobs: []runner.JobResult{{Name: "audit", Stop: runner.StopNoProgress, Limit: 3 * time.Minute}}},
			"idem: not tested: audit made no progress for 3m0s with the network on; nothing was recorded or posted, and the push is cancelled. " +
				"If the job waits on purpose, raise or turn off `hang:` in .idem.yml; else push again"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := slowFooter(c.e); got != c.want {
				t.Errorf("footer\n%q, want\n%q", got, c.want)
			}
		})
	}
}
