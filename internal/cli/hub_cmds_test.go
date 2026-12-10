package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
	"github.com/koficodedat/idem/internal/hub/paths"
)

// lockedBuf is an output a command and a test can use at the same time.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// cmdRig is a registered repo, a hub, and an environment that points idem at both. Nothing here touches the
// machine's real hub, home directory or GitHub.
type cmdRig struct {
	t    *testing.T
	hub  *hubrig.Hub
	repo *hubrig.Repo
}

func newCmdRig(t *testing.T, o hubrig.Options) *cmdRig {
	t.Helper()
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }))
	t.Cleanup(gh.Close)
	repo := hubrig.NewRepo(t, map[string]string{".idem.yml": hubrig.ValidConfig})
	repo.Register()
	h := hubrig.Start(t, o)
	t.Setenv(paths.EnvStateDir, h.Dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GH_TOKEN", "test-token")
	t.Setenv("IDEM_GITHUB_API", gh.URL)
	t.Chdir(repo.Dir)
	return &cmdRig{t: t, hub: h, repo: repo}
}

func (r *cmdRig) run(args ...string) (code int, out, errOut string) {
	var o, e lockedBuf
	code = Execute(args, &o, &e)
	return code, o.String(), e.String()
}

func (r *cmdRig) runTo(out *lockedBuf, args ...string) int {
	var e lockedBuf
	return Execute(args, out, &e)
}

func (r *cmdRig) sha7() string { return r.repo.Head()[:7] }

func mustContain(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("%q does not contain %q", s, p)
		}
	}
}

func holdStep(kind api.VerdictKind, detail string) (hubtest.Step, chan struct{}) {
	ch := make(chan struct{})
	return hubtest.Step{Hold: ch, Verdict: api.Verdict{Kind: kind, Reason: "r", Detail: detail}}, ch
}

func waitFor10s(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting")
}

func TestSubmitQueuesTheBranchWhoseTipItIs(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.repo.Git("checkout", "-q", "-b", "feature-x")
	r.hub.Engine.Pause()
	code, out, errOut := r.run("submit")
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	mustContain(t, out, "idem: queued "+r.sha7()+" (feature-x) · #1 in the queue", "idem wait "+r.sha7())
	if strings.Contains(out, "push goes ahead") {
		t.Errorf("submit is not a push:\n%s", out)
	}
	if runs := r.hub.Runs(); len(runs) != 1 || runs[0].Ref != "refs/heads/feature-x" {
		t.Errorf("runs %+v", runs)
	}
}

func TestSubmitAShaUnderAnotherBranch(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	first := r.repo.Head()
	r.repo.Commit(map[string]string{"f": "1"})
	r.hub.Engine.Pause()
	code, out, errOut := r.run("submit", first, "--branch", "topic")
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	runs := r.hub.Runs()
	if len(runs) != 1 || runs[0].Sha != first || runs[0].Ref != "refs/heads/topic" {
		t.Errorf("runs %+v", runs)
	}
}

func TestSubmitNeedsABranchWhenNoneHasTheTip(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.repo.Git("checkout", "-q", "--detach")
	r.repo.Git("branch", "-q", "-D", "main")
	code, _, errOut := r.run("submit")
	if code != ExitUsage || !strings.Contains(errOut, "--branch") {
		t.Errorf("exit %d: %s", code, errOut)
	}
	if n := len(r.hub.Runs()); n != 0 {
		t.Errorf("%d runs", n)
	}
}

func TestSubmitWithNoHubSaysSo(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Stop()
	code, _, errOut := r.run("submit")
	if code != ExitUsage || !strings.Contains(errOut, "hub: not running: idem hub start") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

func TestWaitExitCodes(t *testing.T) {
	cases := []struct {
		name  string
		steps []hubtest.Step
		code  int
		text  string
	}{
		{"pass", []hubtest.Step{hubtest.Pass("ok")}, 0, "idem: passed"},
		{"failure", []hubtest.Step{hubtest.Fail("failed: e2e")}, 1, "idem: FAILED"},
		{"error", []hubtest.Step{hubtest.Error("no image")}, 3, "idem: not tested"},
		{"not tested", []hubtest.Step{hubtest.NotTested("slow"), hubtest.NotTested("slow")}, 3, "idem: not tested"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newCmdRig(t, hubrig.Options{})
			r.hub.Worker.On(r.repo.Head(), c.steps...)
			if code, out, errOut := r.run("submit", "--branch", "feature-x"); code != 0 {
				t.Fatalf("submit: %d %s%s", code, out, errOut)
			}
			code, out, _ := r.run("wait")
			if code != c.code {
				t.Errorf("exit %d, want %d\n%s", code, c.code, out)
			}
			mustContain(t, out, c.text)
		})
	}
}

func TestWaitOnAFinishedRunReturnsAtOnce(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.run("submit", "--branch", "feature-x")
	waitFor10s(t, func() bool { return r.hub.Runs()[0].Outcome == api.OutcomePass })
	start := time.Now()
	code, out, _ := r.run("wait", r.hub.Runs()[0].ID) // by run id
	if code != 0 || time.Since(start) > 2*time.Second {
		t.Errorf("exit %d after %v\n%s", code, time.Since(start), out)
	}
}

func TestWaitFollowsALiveRunToItsVerdict(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	step, release := holdStep(api.VerdictFailure, "failed: e2e")
	r.hub.Worker.On(r.repo.Head(), step)
	r.run("submit", "--branch", "feature-x")

	var out lockedBuf
	done := make(chan int, 1)
	go func() { done <- r.runTo(&out, "wait", r.sha7()) }()
	waitFor10s(t, func() bool { return strings.Contains(out.String(), "jobs started") })
	select {
	case code := <-done:
		t.Fatalf("wait returned %d while the run was going:\n%s", code, &out)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case code := <-done:
		if code != 1 {
			t.Errorf("exit %d, want 1\n%s", code, &out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait never ended")
	}
	mustContain(t, out.String(), "idem: FAILED "+r.sha7()+": failed: e2e")
}

func TestWaitTimeoutExits124AndTheRunGoesOn(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	step, release := holdStep(api.VerdictPass, "ok")
	defer close(release)
	r.hub.Worker.On(r.repo.Head(), step)
	r.run("submit", "--branch", "feature-x")
	start := time.Now()
	code, out, _ := r.run("wait", "--timeout", "200ms")
	if code != 124 {
		t.Errorf("exit %d, want 124\n%s", code, out)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %v", d)
	}
	mustContain(t, out, "idem: still running; run idem wait "+r.sha7()+" again")
	if o := r.hub.Runs()[0].Outcome; o != api.OutcomeNone {
		t.Errorf("a wait that timed out must not end the run: %q", o)
	}
}

func TestWaitTimeoutNamesThePlaceInLine(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	r.run("submit", "--branch", "feature-x")
	code, out, _ := r.run("wait", "--timeout", "150ms")
	if code != 124 {
		t.Errorf("exit %d, want 124\n%s", code, out)
	}
	mustContain(t, out, "still running, #1 in the queue; run idem wait "+r.sha7()+" again")
}

func TestWaitCancelledAndSupersededExit4(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	r.run("submit", "--branch", "feature-x")
	first := r.sha7()
	if code, out, errOut := r.run("hub", "cancel", first); code != 0 {
		t.Fatalf("cancel: %d %s%s", code, out, errOut)
	}
	if code, out, _ := r.run("wait", first); code != 4 {
		t.Errorf("cancelled: exit %d, want 4\n%s", code, out)
	}

	// The test hub's clock is fixed: move it, or two pushes are "at the same time" and the newer one is a coin toss.
	r.hub.Clock.Advance(time.Minute)
	r.repo.Commit(map[string]string{"f": "1"})
	r.run("submit", "--branch", "feature-y") // second run, on its own branch
	r.hub.Clock.Advance(time.Minute)
	r.repo.Commit(map[string]string{"f": "2"})
	r.run("submit", "--branch", "feature-y") // replaces the one before it
	if code, out, _ := r.run("wait", r.repo.Git("rev-parse", "HEAD~1")); code != 4 {
		t.Errorf("superseded: exit %d, want 4\n%s", code, out)
	}
}

func TestWaitForARunTheHubDoesNotKnowIsAUsageError(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	code, _, errOut := r.run("wait", "deadbeefdeadbeef")
	if code != ExitUsage || !strings.Contains(errOut, "no matching run") {
		t.Errorf("exit %d: %s", code, errOut)
	}
	code, _, errOut = r.run("wait", "r-nope")
	if code != ExitUsage || !strings.Contains(errOut, "no run r-nope") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

func TestWaitWithNoHubSaysSo(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Stop()
	code, _, errOut := r.run("wait")
	if code != ExitUsage || !strings.Contains(errOut, "hub: not running") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

func TestQueueTextListsRunningThenQueuedThenTheBacklog(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	step, release := holdStep(api.VerdictPass, "ok")
	defer close(release)
	r.hub.Worker.On(r.repo.Head(), step)
	r.run("submit", "--branch", "feature-x")
	waitFor10s(t, func() bool { return r.hub.Runs()[0].State == api.StateRunning })
	r.hub.Engine.Pause()
	r.hub.Clock.Advance(time.Minute)
	r.repo.Commit(map[string]string{"f": "1"})
	r.run("submit", "--branch", "feature-y")

	code, out, errOut := r.run("queue")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	mustContain(t, out, "RUNNING", "QUEUED", "feature-x", "feature-y", "#1")
	if strings.Index(out, "RUNNING") > strings.Index(out, "QUEUED") {
		t.Errorf("running runs come first:\n%s", out)
	}
}

func TestQueueSaysWhenThereIsNothing(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	code, out, _ := r.run("queue")
	if code != 0 || !strings.Contains(out, "nothing is running or waiting") {
		t.Errorf("exit %d\n%s", code, out)
	}
}

func TestQueueJSON(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	r.run("submit", "--branch", "feature-x")
	code, out, _ := r.run("queue", "--json")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	var q api.Queue
	if err := json.Unmarshal([]byte(out), &q); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if q.Proto != api.Proto || len(q.Queued) != 1 || q.Queued[0].Sha != r.repo.Head() || q.Running == nil {
		t.Errorf("queue %+v", q)
	}
}

func TestQueueWithNoHubSaysSo(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Stop()
	if code, _, errOut := r.run("queue"); code != ExitUsage || !strings.Contains(errOut, "hub: not running") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

func TestPrintQueueShowsTheBacklogAndClampsAges(t *testing.T) {
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	q := api.Queue{
		Queued: []api.Run{{ID: "r-1", Sha: strings.Repeat("a", 40), Ref: "refs/heads/x", Class: api.ClassNormal, Submitted: now.Add(time.Hour)}},
		Outbox: 3,
	}
	var b bytes.Buffer
	if err := printQueue(&b, q, now); err != nil {
		t.Fatal(err)
	}
	mustContain(t, b.String(), "3 status post(s) waiting", "0s") // a submit time in the future reads as 0s
}

// The queue shows the place the hub sent and the wait it expects; a run with no wait says so.
func TestPrintQueueShowsPlaceAndExpectedWait(t *testing.T) {
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	run := func(id string) api.Run {
		return api.Run{ID: id, Sha: strings.Repeat("a", 40), Ref: "refs/heads/x", Class: api.ClassNormal, Submitted: now}
	}
	q := api.Queue{
		Queued: []api.Run{run("r-1"), run("r-2")},
		Place:  map[string]int{"r-1": 3, "r-2": 4}, // two working runs wait for the lane ahead of them
		WaitMs: map[string]int64{"r-1": (12*time.Minute + 10*time.Second).Milliseconds()},
	}
	var b bytes.Buffer
	if err := printQueue(&b, q, now); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	mustContain(t, out, "#3", "#4", "~13m", "wait unknown")
	// A hub that sends no places and waits is read as before: by position in the list.
	b.Reset()
	if err := printQueue(&b, api.Queue{Queued: []api.Run{run("r-1")}}, now); err != nil {
		t.Fatal(err)
	}
	mustContain(t, b.String(), "#1")
	if strings.Contains(b.String(), "wait unknown") == false {
		t.Errorf("no wait column:\n%s", b.String())
	}
}

// While the hub starts no runs, the queue says why in the words the status uses, and says that the runs start by
// themselves.
func TestPrintQueueSaysWhyTheRunsWait(t *testing.T) {
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	q := api.Queue{
		Queued: []api.Run{{ID: "r-1", Sha: strings.Repeat("a", 40), Ref: "refs/heads/x", Class: api.ClassNormal, Submitted: now}},
		Place:  map[string]int{"r-1": 1},
		WaitMs: map[string]int64{"r-1": time.Hour.Milliseconds()}, // a wait the hub knew before the pause means nothing now
		Pause:  &api.Pause{Cause: api.PauseDisk, Text: "low disk (1.4 GiB free)", Since: now.Add(-2 * time.Minute)},
	}
	var b bytes.Buffer
	if err := printQueue(&b, q, now); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	mustContain(t, out, "paused for 2m0s", "low disk (1.4 GiB free)", "start by themselves", "queued · low disk (1.4 GiB free)")
	if strings.Contains(out, "~60m") || strings.Contains(out, "~1h") {
		t.Errorf("the queue shows a wait while it is paused:\n%s", out)
	}
	// Nothing queued: the pause is still worth a line, since the next push will wait.
	b.Reset()
	if err := printQueue(&b, api.Queue{Pause: q.Pause}, now); err != nil {
		t.Fatal(err)
	}
	mustContain(t, b.String(), "nothing is running or waiting", "paused for 2m0s")
}

// The same through a real server and engine: Docker stops answering, a push waits, and `idem queue`, `--json` and
// `idem hub status` all say so.
func TestQueueAndStatusShowAPausedHub(t *testing.T) {
	src := hubtest.NewHealth()
	r := newCmdRig(t, hubrig.Options{Health: src})
	r.hub.Engine.CheckHealth(context.Background()) // the first reading ends the hold
	src.DockerDown()
	r.hub.Engine.CheckHealth(context.Background())
	r.hub.Engine.CheckHealth(context.Background())
	if code, _, errOut := r.run("submit", "--branch", "feature-x"); code != 0 {
		t.Fatalf("submit during a pause: exit %d: %s", code, errOut)
	}
	if got := r.hub.Runs()[0].State; got != api.StateQueued {
		t.Fatalf("state %s while paused", got)
	}

	code, out, errOut := r.run("queue")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	mustContain(t, out, "paused", "Docker is not answering", "queued · Docker is not answering")

	code, out, _ = r.run("queue", "--json")
	var q api.Queue
	if err := json.Unmarshal([]byte(out), &q); code != 0 || err != nil || q.Pause == nil || q.Pause.Cause != api.PauseDocker {
		t.Errorf("queue --json: exit %d, %v, pause %+v", code, err, q.Pause)
	}

	code, out, _ = r.run("hub", "status")
	if code != 0 {
		t.Fatalf("hub status: exit %d\n%s", code, out)
	}
	mustContain(t, out, "dispatch: paused", "Docker is not answering", "1 queued")

	src.DockerUp()
	r.hub.Engine.CheckHealth(context.Background())
	r.hub.Engine.CheckHealth(context.Background())
	_, out, _ = r.run("hub", "status")
	if strings.Contains(out, "paused") {
		t.Errorf("hub status still says paused:\n%s", out)
	}
}

// `scheduler: off` does not turn the hub's queueing off: it queues by the heavy lane and memory in every mode, and the
// mode decides only container limits. `idem hub status` says so, with the mode the user config has now.
func TestHubStatusSaysWhatTheSchedulerModeMeansForTheHub(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	if err := os.MkdirAll(filepath.Join(cfg, "idem"), 0o755); err != nil {
		t.Fatal(err)
	}
	for mode, limits := range map[string]string{"off": "no container limits", "observe": "no container limits", "enforce": "container limits are set"} {
		if err := os.WriteFile(filepath.Join(cfg, "idem", "config.yml"), []byte("scheduler: "+mode+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := r.run("hub", "status")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		mustContain(t, out, "scheduler: "+mode, "queues by the heavy lane and memory", limits)
	}
}

func TestHubCancelBySha(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	r.run("submit", "--branch", "feature-x")
	code, out, errOut := r.run("hub", "cancel", r.sha7())
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	mustContain(t, out, "idem: cancelled "+r.sha7())
	if o := r.hub.Runs()[0].Outcome; o != api.OutcomeCancelled {
		t.Errorf("outcome %q", o)
	}
	// Nothing live is left to cancel.
	if code, _, errOut := r.run("hub", "cancel", r.sha7()); code != ExitUsage || !strings.Contains(errOut, "no matching run") {
		t.Errorf("second cancel: exit %d: %s", code, errOut)
	}
}

func TestHubCancelByRunID(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	r.run("submit", "--branch", "feature-x")
	id := r.hub.Runs()[0].ID
	if code, out, errOut := r.run("hub", "cancel", id); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if o := r.hub.Runs()[0].Outcome; o != api.OutcomeCancelled {
		t.Errorf("outcome %q", o)
	}
}

func TestStatusAddsTheHubsStateAndKeepsTheRest(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	r.run("submit", "--branch", "feature-x")
	code, out, errOut := r.run("status")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	mustContain(t, out, "commit "+r.sha7(), "pass record: none", "GitHub: no idem status",
		"hub: run "+r.hub.Runs()[0].ID+" (feature-x) queued, #1 in the queue")
}

func TestStatusSaysSoWhenTheHubIsDown(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Stop()
	code, out, _ := r.run("status")
	if code != 0 {
		t.Fatalf("status must work without the hub, exit %d\n%s", code, out)
	}
	mustContain(t, out, "hub: not running: idem hub start", "pass record: none")
}

func TestStatusSaysWhenTheHubHasNoRunForTheCommit(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	_, out, _ := r.run("status")
	mustContain(t, out, "hub: no run for this commit")
}

func TestStatusIsUnchangedOutsideHubMode(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.repo.Git("config", "--unset", "idem.hub")
	code, out, _ := r.run("status")
	if code != 0 || strings.Contains(out, "hub:") {
		t.Errorf("exit %d\n%s", code, out)
	}
	_, js, _ := r.run("status", "--json")
	if strings.Contains(js, `"hub"`) {
		t.Errorf("the JSON must not mention the hub outside hub mode:\n%s", js)
	}
}

func TestStatusJSONCarriesTheHubRuns(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	r.run("submit", "--branch", "feature-x")
	_, out, _ := r.run("status", "--json")
	var rep struct {
		Hub struct {
			Runs []api.Run `json:"runs"`
		} `json:"hub"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil || len(rep.Hub.Runs) != 1 || rep.Hub.Runs[0].Sha != r.repo.Head() {
		t.Errorf("%v\n%s", err, out)
	}
}
