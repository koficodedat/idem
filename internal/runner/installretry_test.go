package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/ui"
)

// attemptExec plays one behavior per step call, in order: "block" waits for the stop idem sends, "ok" exits 0 and
// "fail" exits 1. It records the time each step had left and the jobs whose containers were discarded.
type attemptExec struct {
	plan      []string
	onBlock   func() // called as a "block" step starts
	mu        sync.Mutex
	left      []time.Duration
	discarded []string
}

func (a *attemptExec) step(ctx context.Context, _ *config.Job, _ int, _ config.Step, _ io.Writer) (int, error) {
	a.mu.Lock()
	n := len(a.left)
	a.left = append(a.left, 0)
	if d, ok := ctx.Deadline(); ok {
		a.left[n] = time.Until(d)
	}
	how := "ok"
	if n < len(a.plan) {
		how = a.plan[n]
	}
	a.mu.Unlock()
	switch how {
	case "block":
		if a.onBlock != nil {
			a.onBlock()
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(10 * time.Second):
			return 0, nil
		}
	case "fail":
		return 1, nil
	}
	return 0, nil
}

func (a *attemptExec) finish(context.Context, *config.Job, bool) (map[string]string, error) {
	return nil, nil
}

func (a *attemptExec) discard(_ context.Context, job string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.discarded = append(a.discarded, job)
}

func (a *attemptExec) steps() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.left)
}

// runNamed runs the job `name` with the given YAML options natively, as runYAML does, and returns its result, its log
// and what the view was told.
func runNamed(t *testing.T, ctx context.Context, mon *load.Monitor, ex executor, name, opts string) (JobResult, string, string) {
	t.Helper()
	cfg, err := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {" + name + ": {" + opts + ", steps: [{run: x}]}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	var seen bytes.Buffer
	o := Options{Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: "abc", RunID: "R", LogDir: t.TempDir(), LockDir: t.TempDir(),
		View: &ui.Plain{W: &seen}, Monitor: mon, Native: true, Alive: func(lock.Holder) bool { return true }, abort: func(error) {}}
	r := runJob(ctx, o, ex, cfg.Jobs[name])
	log, err := os.ReadFile(r.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	return r, string(log), seen.String()
}

// An install job its own timeout stopped is tried once more with twice the budget, before the run is not tested. A
// second timeout ends it as before, with the retry's budget. A failing install, a job that is not an install, one
// without the network, and a stop that is not its own timeout are never tried again.
func TestInstallTimeoutRetriesOnce(t *testing.T) {
	const note = "install timed out after 100ms, retrying once with 200ms"
	for _, mode := range []string{"observe", "off"} {
		mon := func(t *testing.T) *load.Monitor {
			if mode == "off" {
				return nil
			}
			return observeMon(t)
		}
		t.Run(mode+"/timeout then success", func(t *testing.T) {
			ex := &attemptExec{plan: []string{"block", "ok"}}
			m := mon(t)
			r, log, seen := runNamed(t, context.Background(), m, ex, "install", "network: true, timeout: 100ms")
			if !r.OK || r.Stop != "" || r.StoppedBy != "" || r.NotTested || r.Failure() || r.Reason != "" {
				t.Fatalf("want a pass: %+v", r)
			}
			if ex.steps() != 2 {
				t.Errorf("steps %d, want 2", ex.steps())
			}
			if ex.left[1] <= 150*time.Millisecond || ex.left[1] > 200*time.Millisecond {
				t.Errorf("retry had %v left, want about twice the 100ms timeout", ex.left[1])
			}
			if !strings.Contains(log, "[idem] "+note+"\n") || !strings.Contains(seen, note) {
				t.Errorf("the retry is not said in the log %q and the view %q", log, seen)
			}
			if len(ex.discarded) != 1 || ex.discarded[0] != "install" {
				t.Errorf("containers of the first attempt discarded %v, want [install]", ex.discarded)
			}
			if mode == "observe" {
				// Both attempts have a metrics line, and the first is honest about its stop.
				ls := jobLines(t, m)
				if len(ls) != 2 || ls[0].Stop != StopTimeout || ls[0].Attempt != 0 || ls[1].Stop != "" || ls[1].Attempt != 1 {
					t.Errorf("job lines %+v", ls)
				}
			}
		})
		t.Run(mode+"/timeout then timeout", func(t *testing.T) {
			ex := &attemptExec{plan: []string{"block", "block", "ok"}}
			r, log, _ := runNamed(t, context.Background(), mon(t), ex, "install", "network: true, timeout: 100ms")
			if ex.steps() != 2 {
				t.Fatalf("steps %d, want 2: one retry, never a third attempt", ex.steps())
			}
			if r.OK || r.Reason == "" || !strings.HasPrefix(r.Reason, "timed out after 200ms") {
				t.Errorf("reason %q, want the retry's timeout", r.Reason)
			}
			if mode == "observe" {
				if r.Stop != StopTimeout || r.Limit != 200*time.Millisecond || r.Failure() {
					t.Errorf("want not tested with the retry's limit: %+v", r)
				}
			} else if !r.Failure() {
				t.Errorf("scheduler off: a timeout stays a failure: %+v", r)
			}
			if strings.Count(log, "retrying once") != 1 {
				t.Errorf("log %q", log)
			}
		})
	}
	t.Run("a failing install is a real failure", func(t *testing.T) {
		ex := &attemptExec{plan: []string{"fail", "ok"}}
		r, log, _ := runNamed(t, context.Background(), observeMon(t), ex, "install", "network: true, timeout: 100ms")
		if ex.steps() != 1 || r.OK || !r.Failure() || r.Reason != "exit code 1" || strings.Contains(log, "retrying") || len(ex.discarded) != 0 {
			t.Errorf("steps %d, discarded %v, %+v", ex.steps(), ex.discarded, r)
		}
	})
	t.Run("not retried", func(t *testing.T) {
		for _, c := range []struct{ name, job, opts string }{
			{"a job that is not an install", "build", "network: true, timeout: 100ms"},
			{"an install without the network", "install", "timeout: 100ms"},
		} {
			t.Run(c.name, func(t *testing.T) {
				ex := &attemptExec{plan: []string{"block", "ok"}}
				r, _, _ := runNamed(t, context.Background(), observeMon(t), ex, c.job, c.opts)
				if ex.steps() != 1 || r.Stop != StopTimeout || r.OK || len(ex.discarded) != 0 {
					t.Errorf("steps %d, discarded %v, %+v", ex.steps(), ex.discarded, r)
				}
			})
		}
	})
	t.Run("the push clock is not retried", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		ex := &attemptExec{plan: []string{"block", "ok"}, onBlock: func() { cancel(runDeadline{limit: time.Minute}) }}
		r, log, _ := runNamed(t, ctx, observeMon(t), ex, "install", "network: true, timeout: 5s")
		if ex.steps() != 1 || r.OK || r.StoppedBy != StopRunDeadline || strings.Contains(log, "retrying") || len(ex.discarded) != 0 {
			t.Errorf("steps %d, %+v, log %q", ex.steps(), r, log)
		}
	})
	t.Run("an interrupt is not retried", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		ex := &attemptExec{plan: []string{"block", "ok"}, onBlock: func() { cancel(errors.New("interrupted")) }}
		r, log, _ := runNamed(t, ctx, observeMon(t), ex, "install", "network: true, timeout: 5s")
		if ex.steps() != 1 || r.OK || strings.Contains(log, "retrying") {
			t.Errorf("steps %d, %+v, log %q", ex.steps(), r, log)
		}
	})
}

func TestInstallRetryTimeout(t *testing.T) {
	for _, c := range []struct {
		in, want time.Duration
		ok       bool
	}{
		{4 * time.Minute, 8 * time.Minute, true},
		{5 * time.Minute, 10 * time.Minute, true},
		{15 * time.Minute, 20 * time.Minute, true}, // doubled would pass the cap
		{20 * time.Minute, 0, false},               // already at the cap: a retry would add nothing
		{time.Hour, 0, false},
	} {
		got, ok := installRetryTimeout(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("installRetryTimeout(%v) = %v, %v; want %v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}
