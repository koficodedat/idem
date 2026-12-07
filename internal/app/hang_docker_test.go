//go:build docker

package app

import (
	"strings"
	"testing"
)

// A container job with the network off that hangs is a failure (design §4.8.6), and the run record marks the job
// hung, so a reader of the record can tell a hang from a test that failed.
func TestHungJobIsMarkedInTheRunRecord(t *testing.T) {
	e := laneEnv(t, t.TempDir(), "  hungrecord:\n    hang: 10s\n    steps:\n      - run: 'sleep 60'\n")
	t.Cleanup(func() { removeNamed("-hungrecord-") })
	sha := e.mustGit("rev-parse", "HEAD")
	code, out := e.idemRun("scheduler: observe\n")
	if code != 1 || !strings.Contains(out, "hung") {
		t.Fatalf("idem run exited %d, want 1 (hung, network off):\n%s", code, out)
	}
	runs, err := e.store().Runs(sha)
	if err != nil || len(runs) != 1 {
		t.Fatalf("%d run records (%v), want 1", len(runs), err)
	}
	for _, j := range runs[0].Jobs {
		if j.Name == "hungrecord" {
			if !j.Hung || j.OK {
				t.Errorf("job record %+v: want hung and failed", j)
			}
			return
		}
	}
	t.Errorf("no job record for hungrecord: %+v", runs[0].Jobs)
}
