package runner

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/ui"
	"github.com/koficodedat/idem/internal/userconfig"
)

const nativeYAML = `version: 1
image: {ref: ghcr.io/o/r-ci}
jobs:
  lint:
    steps: [{run: "true"}]
  unit:
    steps: [{run: "true"}]
  e2e:
    needs: [unit]
    steps: [{run: "exit 3"}]
  report:
    needs: [e2e]
    steps: [{run: "true"}]
`

// Review focus 4: turning the scheduler on must not change what a run does, only record it.
func TestObserveDoesNotChangeARun(t *testing.T) {
	cfg, err := config.Parse([]byte(nativeYAML))
	if err != nil {
		t.Fatal(err)
	}
	repoDir := t.TempDir()
	run := func(mon *load.Monitor) *Result {
		t.Helper()
		res, err := Run(context.Background(), Options{
			Repo: &git.Repo{Dir: repoDir}, Config: cfg, Sha: "abc", Tree: "tree", Mode: plan.Full, Native: true, Parallel: 2,
			View: &ui.Plain{W: io.Discard}, RunID: "R", LockDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"), Monitor: mon,
			Alive: func(lock.Holder) bool { return true },
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	shape := func(r *Result) (ok bool, jobs []string, failed []string) {
		for _, j := range r.Jobs {
			state := "ok"
			if j.Skipped {
				state = "skipped"
			} else if !j.OK {
				state = "failed"
			}
			jobs = append(jobs, j.Name+":"+state)
		}
		return r.OK, jobs, r.Failed(cfg.JobOrder)
	}

	off := run(nil)
	dir := t.TempDir()
	mon := &load.Monitor{
		Mode: userconfig.Observe, Store: sched.Store{Dir: dir + "/sched"}, MetricsDir: dir + "/metrics",
		Repo: "r", Sha: "abc", RunID: "R", Poll: 10 * time.Millisecond,
		Take: func(context.Context) (sched.Sample, error) { return sched.Sample{}, nil },
	}
	on := run(mon)
	mon.Finish(load.RunEnd{OK: on.OK, Total: 4})

	ok1, jobs1, failed1 := shape(off)
	ok2, jobs2, failed2 := shape(on)
	if ok1 != ok2 || !reflect.DeepEqual(jobs1, jobs2) || !reflect.DeepEqual(failed1, failed2) {
		t.Errorf("scheduler changed the run:\n off: %v %v %v\n on:  %v %v %v", ok1, jobs1, failed1, ok2, jobs2, failed2)
	}
	if ok1 || len(failed1) != 1 || failed1[0] != "e2e" {
		t.Errorf("fixture is meant to fail e2e: %v %v", ok1, failed1)
	}

	// And the observed run left lines behind: one per job that started, and one for the run.
	ls, _ := metrics.Read(dir+"/metrics", time.Now().Add(-time.Hour))
	jobs, runs := 0, 0
	for _, l := range ls {
		switch l.Kind {
		case metrics.KindJob:
			jobs++
		case metrics.KindRun:
			runs++
		}
	}
	if jobs != 3 || runs != 1 { // report was skipped, so it never started
		t.Errorf("%d job lines and %d run lines: %+v", jobs, runs, ls)
	}
	if es, _ := os.ReadDir(dir + "/sched/leases"); len(es) != 0 {
		t.Errorf("leases left behind: %v", es)
	}
}
