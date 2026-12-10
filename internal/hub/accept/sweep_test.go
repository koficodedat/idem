package accept

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
)

func refsOf(t *testing.T, common string) string {
	t.Helper()
	return git(t, common, "for-each-ref", "--format=%(refname)", "refs/idem/hub/")
}

// Run files are kept for weeks, so a hub that restarts sees every finished run it ever had. If its first sweep ran
// git once per run, a long history would keep it from stamping progress and the watchdog would restart it forever.
// Reconcile has already cleared those pins, so it also marks those runs released and Sweep leaves them alone.
func TestReconcileMarksFinishedRunsReleasedSoSweepRunsNoGit(t *testing.T) {
	_, common, sha := newRepo(t)
	old := New()
	var runs []api.Run
	for i := 0; i < 4; i++ {
		r := runOf(common, sha, fmt.Sprintf("r-%d", i))
		if err := old.Accept(r); err != nil {
			t.Fatal(err)
		}
		r.State = api.StateDone
		runs = append(runs, r)
	}
	next := New() // the hub after a restart
	if err := next.Reconcile(runs, nil); err != nil {
		t.Fatal(err)
	}
	if refs := refsOf(t, common); refs != "" {
		t.Fatalf("reconcile left pins of finished runs: %s", refs)
	}
	// If Sweep ran git for these runs it would delete this ref again.
	git(t, common, "update-ref", runs[0].PinRef, sha)
	if errs := next.Sweep(runs, nil); len(errs) != 0 {
		t.Fatal(errs)
	}
	if refs := refsOf(t, common); refs != runs[0].PinRef {
		t.Errorf("Sweep touched a run that Reconcile had released: %q", refs)
	}
}

func TestSweepIsBoundedPerCallAndFinishesOnTheNext(t *testing.T) {
	old := sweepBatch
	sweepBatch = 3
	defer func() { sweepBatch = old }()
	_, common, sha := newRepo(t)
	p := New()
	var runs []api.Run
	for i := 0; i < 5; i++ {
		r := runOf(common, sha, fmt.Sprintf("r-%d", i))
		if err := p.Accept(r); err != nil {
			t.Fatal(err)
		}
		r.State = api.StateDone
		runs = append(runs, r)
	}
	ticks := 0
	if errs := p.Sweep(runs, func() { ticks++ }); len(errs) != 0 {
		t.Fatal(errs)
	}
	if got := len(strings.Fields(refsOf(t, common))); got != 2 {
		t.Errorf("%d pins left after the first sweep, want 2 (a batch of 3 was released)", got)
	}
	if ticks == 0 {
		t.Error("a sweep must report progress while it works")
	}
	if errs := p.Sweep(runs, nil); len(errs) != 0 {
		t.Fatal(errs)
	}
	if refs := refsOf(t, common); refs != "" {
		t.Errorf("pins left after the second sweep: %s", refs)
	}
}

// A hub that died between saving a run and pinning it leaves a run with no pin and no runs directory (plan 3.2).
func TestReconcilePinsEveryRunThatIsStillWaiting(t *testing.T) {
	_, common, sha := newRepo(t)
	queued := runOf(common, sha, "r-q")
	running := runOf(common, sha, "r-r")
	running.State = api.StateRunning
	if err := New().Reconcile([]api.Run{queued, running}, nil); err != nil {
		t.Fatal(err)
	}
	if refs := refsOf(t, common); !strings.Contains(refs, "r-q") || !strings.Contains(refs, "r-r") {
		t.Errorf("refs %q: both waiting runs must be pinned", refs)
	}
	if _, err := os.Stat(filepath.Join(common, "idem", "runs", sha)); err != nil {
		t.Errorf("the runs directory is missing: %v", err)
	}
}

func TestReconcileReportsARepoItCannotInspect(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "afile")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	broken := runOf(filepath.Join(file, ".git"), strings.Repeat("a", 40), "r-1") // a path below a regular file
	err := New().Reconcile([]api.Run{broken}, nil)
	if err == nil || !strings.Contains(err.Error(), file) {
		t.Fatalf("want an error naming the path, got %v", err)
	}
	gone := runOf(filepath.Join(dir, "no", "such", ".git"), strings.Repeat("a", 40), "r-2")
	gone.State = api.StateDone // nothing to pin; only the stale pins of a missing repo, which went with it
	if err := New().Reconcile([]api.Run{gone}, nil); err != nil {
		t.Errorf("a finished run in a repo that is gone is not an error: %v", err)
	}
}

// Sweep and Accept must not interleave: a run that finished before Accept ran must still end with no pin.
func TestAcceptAndSweepNeverLeaveAPinOfAFinishedRun(t *testing.T) {
	_, common, sha := newRepo(t)
	for i := 0; i < 15; i++ {
		p := New()
		r := runOf(common, sha, fmt.Sprintf("r-%d", i))
		r.State = api.StateDone // already finished when its handler gets to Accept
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = p.Sweep([]api.Run{r}, nil) }()
		go func() { defer wg.Done(); _ = p.Accept(r) }()
		wg.Wait()
		_ = p.Sweep([]api.Run{r}, nil) // the next pulse
		if refs := refsOf(t, common); refs != "" {
			t.Fatalf("round %d: pin left for a finished run: %s", i, refs)
		}
	}
}
