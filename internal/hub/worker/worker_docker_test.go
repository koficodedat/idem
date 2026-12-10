//go:build docker

package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/hub/api"
)

const busyboxIndex = "sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

func platform(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("docker", "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}").Output()
	if err != nil {
		t.Skip("docker not available")
	}
	return strings.TrimSpace(string(out))
}

func busybox(t *testing.T, jobs string) string {
	return "version: 1\nimage:\n  ref: busybox\n  index: " + busyboxIndex + "\n  platforms:\n    " + platform(t) + ": " + busyboxIndex +
		"\nlimits: {job: 1m}\njobs:\n" + jobs
}

// hubWorker is a worker over a scratch state directory and a docker client of its own host id, so a test never
// reaps or lists what a real idem on this machine made.
func hubWorker(t *testing.T) (*Worker, *docker.CLI) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // the user's own scheduler setting is not under test
	d := &docker.CLI{Host: "idem-test-" + strconv.FormatInt(time.Now().UnixNano(), 36)}
	t.Cleanup(func() { removeAll(d) })
	return New(Options{StateDir: t.TempDir(), Docker: d}), d
}

func removeAll(d *docker.CLI) {
	for _, kind := range [][]string{{"ps", "-aq"}, {"volume", "ls", "-q"}} {
		out, _ := exec.Command("docker", append(kind, "--filter", "label=idem.host="+d.Host)...).Output()
		for _, id := range strings.Fields(string(out)) {
			if kind[0] == "ps" {
				_ = exec.Command("docker", "rm", "-f", "-v", id).Run()
			} else {
				_ = exec.Command("docker", "volume", "rm", "-f", id).Run()
			}
		}
	}
}

func leftovers(d *docker.CLI) string {
	var all []string
	for _, kind := range [][]string{{"ps", "-aq"}, {"volume", "ls", "-q"}} {
		out, _ := exec.Command("docker", append(kind, "--filter", "label=idem.host="+d.Host)...).Output()
		all = append(all, strings.Fields(string(out))...)
	}
	return strings.Join(all, " ")
}

func runFor(t *testing.T, jobs string) api.Run {
	t.Helper()
	dir, common, sha := gitRepo(t, map[string]string{".idem.yml": busybox(t, jobs)})
	return runOf(common, dir, sha)
}

func TestAGreenRunPassesAndLeavesNothingBehind(t *testing.T) {
	w, d := hubWorker(t)
	run := runFor(t, "  check: {steps: [{run: 'echo checked'}]}\n")
	v := &recView{}
	got := w.Run(context.Background(), run, v)
	if got.Kind != api.VerdictPass || !strings.HasPrefix(got.Detail, "img="+platform(t)+" v=") {
		t.Fatalf("verdict %+v\n%s", got, v.text())
	}
	if v.started != 1 {
		t.Errorf("Started called %d times", v.started)
	}
	for _, want := range []string{"preparing", "running 0/1 · check started", "running 1/1 · check passed"} {
		if !strings.Contains(v.text(), want) {
			t.Errorf("no %q in:\n%s", want, v.text())
		}
	}
	// The output is in the job log, in the repository, and nowhere else.
	logs, _ := filepath.Glob(filepath.Join(run.Source.Path, "idem", "logs", run.Sha, "*", "check.log"))
	if len(logs) != 1 {
		t.Fatalf("job logs: %v", logs)
	}
	if b, _ := os.ReadFile(logs[0]); !strings.Contains(string(b), "checked") {
		t.Errorf("log %q", b)
	}
	if left := leftovers(d); left != "" {
		t.Errorf("containers or volumes left behind: %s", left)
	}
}

// A sync run stops at limits.run; nobody waits on a hub run, so it has no run clock.
func TestTheRunClockDoesNotApply(t *testing.T) {
	w, _ := hubWorker(t)
	cfg := strings.Replace(busybox(t, "  slow: {steps: [{run: 'sleep 6'}]}\n"), "limits: {job: 1m}", "limits: {run: 2s, job: 1m}", 1)
	dir, common, sha := gitRepo(t, map[string]string{".idem.yml": cfg})
	got := w.Run(context.Background(), runOf(common, dir, sha), &recView{})
	if got.Kind != api.VerdictPass {
		t.Fatalf("verdict %+v: limits.run stopped a run of the hub", got)
	}
}

func TestAFailingJobFailsTheRunByName(t *testing.T) {
	w, _ := hubWorker(t)
	run := runFor(t, "  lint: {steps: [{run: 'true'}]}\n  check: {needs: [lint], steps: [{run: 'test -f missing'}]}\n")
	got := w.Run(context.Background(), run, &recView{})
	if got.Kind != api.VerdictFailure || got.Detail != "failed: check" {
		t.Fatalf("verdict %+v", got)
	}
}

// A commit whose pass an earlier run recorded runs only its live jobs, and says it reused the pass.
func TestARepeatOfAPassedTreeReusesIt(t *testing.T) {
	w, _ := hubWorker(t)
	run := runFor(t, "  check: {steps: [{run: 'true'}]}\n")
	if got := w.Run(context.Background(), run, &recView{}); got.Kind != api.VerdictPass {
		t.Fatalf("first run %+v", got)
	}
	v := &recView{}
	got := w.Run(context.Background(), run, v)
	if got.Kind != api.VerdictPass || !strings.Contains(v.text(), "reusing the pass") {
		t.Fatalf("second run %+v\n%s", got, v.text())
	}
}

// Cancelling the run stops its containers and removes everything it made, as an interrupted sync run does.
func TestCancellingARunStopsItsContainersAndFreesItsLocks(t *testing.T) {
	w, d := hubWorker(t)
	run := runFor(t, "  hold: {exclusive: e2e, steps: [{run: 'sleep 120'}]}\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := &recView{}
	done := make(chan api.Verdict, 1)
	go func() { done <- w.Run(ctx, run, v) }()
	waitFor(t, 60*time.Second, func() bool { return strings.Contains(v.text(), "hold started") })
	if _, err := os.Stat(filepath.Join(w.o.StateDir, "locks", "e2e.lock")); err != nil {
		t.Fatalf("the job does not hold its lock: %v", err)
	}
	cancel()
	select {
	case got := <-done:
		if got.Kind != api.VerdictNotTested || got.Reason != "interrupted" {
			t.Errorf("verdict %+v", got)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the run did not stop")
	}
	if left := leftovers(d); left != "" {
		t.Errorf("containers or volumes left behind: %s", left)
	}
	if _, err := os.Stat(filepath.Join(w.o.StateDir, "locks", "e2e.lock")); err == nil {
		t.Error("the lock is still held")
	}
	if leases, _ := filepath.Glob(filepath.Join(w.o.StateDir, "sched", "leases", "*.json")); len(leases) != 0 {
		t.Errorf("leases left: %v", leases)
	}
}

// Every run of the hub carries the hub's pid. Two runs that want one exclusive lock must still take turns.
func TestTwoRunsOfOneProcessTakeTurnsAtAnExclusiveLock(t *testing.T) {
	w, _ := hubWorker(t)
	jobs := "  hold: {exclusive: e2e, steps: [{run: 'sleep 4'}]}\n"
	a, b := runFor(t, jobs), runFor(t, jobs+"  other: {steps: [{run: 'true'}]}\n")
	start := time.Now()
	var wg sync.WaitGroup
	var got [2]api.Verdict
	for i, r := range []api.Run{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = w.Run(context.Background(), r, &recView{})
		}()
	}
	wg.Wait()
	for i, v := range got {
		if v.Kind != api.VerdictPass {
			t.Fatalf("run %d: %+v", i, v)
		}
	}
	if took := time.Since(start); took < 8*time.Second {
		t.Errorf("both runs held the lock at once: %v for two 4 s jobs", took)
	}
}

func waitFor(t *testing.T, d time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out waiting")
}
