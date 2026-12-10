package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/github"
)

const repairWorkflow = ".github/workflows/ci.yml"

var repairSha = strings.Repeat("a", 40)

// fakeRuns serves the workflow runs of one commit. Each list request gets the next entry of script (the last one
// repeats), and every rerun request is recorded.
type fakeRuns struct {
	mu     sync.Mutex
	script [][]github.Run
	lists  int
	reruns []string
	clock  time.Time
	slept  time.Duration
	// From the Nth list request on (1-based; 0 never), the server answers 403, or hangs until the client gives up.
	failListsFrom, hangListsFrom int
}

func newFakeRuns(t *testing.T, script ...[]github.Run) (*App, *fakeRuns, *bytes.Buffer) {
	t.Helper()
	f := &fakeRuns{script: script, clock: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rerun-failed-jobs"):
			f.reruns = append(f.reruns, r.URL.Path)
			w.WriteHeader(201)
		case r.URL.Path == "/repos/o/r/actions/runs":
			i := min(f.lists, len(f.script)-1)
			f.lists++
			if f.failListsFrom > 0 && f.lists >= f.failListsFrom {
				w.WriteHeader(403)
				return
			}
			if f.hangListsFrom > 0 && f.lists >= f.hangListsFrom {
				f.mu.Unlock()
				<-r.Context().Done()
				f.mu.Lock()
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"total_count": len(f.script[i]), "workflow_runs": f.script[i]})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	out := &bytes.Buffer{}
	a := &App{
		Out:        out,
		GitHub:     &github.Client{Token: "t", BaseURL: srv.URL},
		Now:        func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.clock },
		repairWait: 2 * time.Minute,
		repairPoll: 5 * time.Second,
		sleep: func(_ context.Context, d time.Duration) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.clock = f.clock.Add(d)
			f.slept += d
		},
	}
	return a, f, out
}

func repair(a *App) {
	a.repairRuns(context.Background(), a.GitHub, "o", "r", repairSha, repairWorkflow, true)
}

func run(id int64, event, status, conclusion string) github.Run {
	return github.Run{ID: id, Path: repairWorkflow, Event: event, Status: status, Conclusion: conclusion}
}

// The hub posts the pass while the verify run is still in progress; the run then fails on the pending status and
// must be rerun once it has concluded.
func TestRepairWaitsForTheVerifyRunThenRerunsIt(t *testing.T) {
	a, f, out := newFakeRuns(t,
		[]github.Run{run(1, "pull_request", "in_progress", "")},
		[]github.Run{run(1, "pull_request", "in_progress", "")},
		[]github.Run{run(1, "pull_request", "completed", "failure")})
	repair(a)
	if len(f.reruns) != 1 || !strings.HasSuffix(f.reruns[0], "/runs/1/rerun-failed-jobs") {
		t.Errorf("reruns %v", f.reruns)
	}
	if f.slept != 10*time.Second {
		t.Errorf("waited %v, want two polls of 5s", f.slept)
	}
	if !strings.Contains(out.String(), "reran failed") {
		t.Errorf("output %q", out.String())
	}
}

func TestRepairWaitsForAQueuedRun(t *testing.T) {
	a, f, _ := newFakeRuns(t,
		[]github.Run{run(1, "pull_request", "queued", "")},
		[]github.Run{run(1, "pull_request", "completed", "failure")})
	repair(a)
	if len(f.reruns) != 1 {
		t.Errorf("reruns %v", f.reruns)
	}
}

func TestRepairLeavesARunThatPassed(t *testing.T) {
	a, f, _ := newFakeRuns(t,
		[]github.Run{run(1, "pull_request", "in_progress", "")},
		[]github.Run{run(1, "pull_request", "completed", "success")})
	repair(a)
	if len(f.reruns) != 0 {
		t.Errorf("reruns %v", f.reruns)
	}
}

// A run that concluded already needs no waiting.
func TestRepairDoesNotWaitWhenNothingRuns(t *testing.T) {
	a, f, _ := newFakeRuns(t, []github.Run{run(1, "pull_request", "completed", "failure")})
	repair(a)
	if len(f.reruns) != 1 || f.slept != 0 || f.lists != 1 {
		t.Errorf("reruns %v, slept %v, lists %d", f.reruns, f.slept, f.lists)
	}
}

// Only a run of the verify workflow is waited for: another workflow may run for an hour.
func TestRepairIgnoresOtherWorkflowsWhenWaiting(t *testing.T) {
	other := run(2, "pull_request", "in_progress", "")
	other.Path = ".github/workflows/slow.yml"
	a, f, _ := newFakeRuns(t, []github.Run{run(1, "pull_request", "completed", "failure"), other})
	repair(a)
	if len(f.reruns) != 1 || f.slept != 0 {
		t.Errorf("reruns %v, slept %v", f.reruns, f.slept)
	}
}

// The wait is bounded: a run that never ends is left alone after about two minutes.
func TestRepairGivesUpWaiting(t *testing.T) {
	a, f, out := newFakeRuns(t, []github.Run{run(1, "pull_request", "in_progress", "")})
	repair(a)
	if f.slept != 2*time.Minute {
		t.Errorf("waited %v", f.slept)
	}
	if len(f.reruns) != 0 {
		t.Errorf("reruns %v", f.reruns)
	}
	if !strings.Contains(out.String(), "still running") {
		t.Errorf("output %q", out.String())
	}
}

// A failed push run is named, never rerun, and it too is waited for.
func TestRepairNamesAPushRunAfterWaiting(t *testing.T) {
	a, f, out := newFakeRuns(t,
		[]github.Run{run(7, "push", "in_progress", "")},
		[]github.Run{run(7, "push", "completed", "failure")})
	repair(a)
	if len(f.reruns) != 0 || !strings.Contains(out.String(), "run 7 (push) failed") {
		t.Errorf("reruns %v, output %q", f.reruns, out.String())
	}
}

func TestRepairStopsWaitingWhenCancelled(t *testing.T) {
	a, f, _ := newFakeRuns(t, []github.Run{run(1, "pull_request", "in_progress", "")})
	ctx, cancel := context.WithCancel(context.Background())
	a.sleep = func(context.Context, time.Duration) { cancel() }
	a.repairRuns(ctx, a.GitHub, "o", "r", repairSha, repairWorkflow, true)
	if f.lists > 2 {
		t.Errorf("kept polling after the cancel: %d lists", f.lists)
	}
}

// The git hook that posts a pass must not hold git up: it looks once and never waits.
func TestRepairWithoutWaitingLooksOnce(t *testing.T) {
	a, f, _ := newFakeRuns(t,
		[]github.Run{run(1, "pull_request", "completed", "failure"), run(2, "pull_request", "in_progress", "")},
		[]github.Run{run(1, "pull_request", "completed", "failure"), run(2, "pull_request", "completed", "failure")})
	a.repairRuns(context.Background(), a.GitHub, "o", "r", repairSha, repairWorkflow, false)
	if f.lists != 1 || f.slept != 0 || len(f.reruns) != 1 {
		t.Errorf("lists %d, slept %v, reruns %v", f.lists, f.slept, f.reruns)
	}
}

// A poll that fails after an earlier one saw a failed run must not lose that run: the hook that posted the pass
// does not come back for it.
func TestRepairKeepsWhatItSawWhenALaterPollFails(t *testing.T) {
	a, f, out := newFakeRuns(t, []github.Run{run(1, "pull_request", "completed", "failure"), run(2, "pull_request", "in_progress", "")})
	f.failListsFrom = 2
	repair(a)
	if len(f.reruns) != 1 || !strings.HasSuffix(f.reruns[0], "/runs/1/rerun-failed-jobs") {
		t.Errorf("reruns %v, output %q", f.reruns, out.String())
	}
}

// A poll that hangs is cut off at the deadline, not allowed to run past it.
// With the real clock and timeouts, a run that never ends gives the "still running" line, not a context error.
func TestRepairRealTimeoutSaysStillRunning(t *testing.T) {
	a, f, out := newFakeRuns(t, []github.Run{run(1, "pull_request", "in_progress", "")})
	a.Now, a.sleep = nil, nil
	a.repairWait, a.repairPoll = 100*time.Millisecond, 20*time.Millisecond
	repair(a)
	if !strings.Contains(out.String(), "still running") || strings.Contains(out.String(), "deadline") {
		t.Errorf("output %q", out.String())
	}
	if len(f.reruns) != 0 {
		t.Errorf("reruns %v", f.reruns)
	}
}

// The same when the last poll is the one that hangs.
func TestRepairHungPollSaysStillRunning(t *testing.T) {
	a, f, out := newFakeRuns(t, []github.Run{run(1, "pull_request", "in_progress", "")})
	f.hangListsFrom = 2
	a.Now, a.sleep = nil, nil
	a.repairWait, a.repairPoll = 100*time.Millisecond, 20*time.Millisecond
	repair(a)
	if !strings.Contains(out.String(), "still running") || strings.Contains(out.String(), "deadline") {
		t.Errorf("output %q", out.String())
	}
}

func TestRepairCutsOffAPollThatRunsPastTheDeadline(t *testing.T) {
	a, f, _ := newFakeRuns(t, []github.Run{run(1, "pull_request", "completed", "failure"), run(2, "pull_request", "in_progress", "")})
	f.hangListsFrom = 2
	a.repairWait, a.repairPoll = 100*time.Millisecond, 10*time.Millisecond
	start := time.Now()
	repair(a)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v", took)
	}
	if len(f.reruns) != 1 {
		t.Errorf("reruns %v", f.reruns)
	}
}
