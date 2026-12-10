package app

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
	"github.com/koficodedat/idem/internal/hub/server"
)

const zeros = "0000000000000000000000000000000000000000"

// syncBuf is a writer a hook and a test can use at the same time.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// fastEnsure reaches the hub at sock with timeouts of milliseconds, so the fail-closed paths are quick.
func fastEnsure(sock string) client.EnsureOptions {
	return client.EnsureOptions{
		Options: client.Options{Socket: sock, HelloTimeout: 200 * time.Millisecond, Version: "0.5.0"},
		Wait:    100 * time.Millisecond, Poll: 10 * time.Millisecond,
	}
}

// useHub points the hooks at the hub on sock for the test.
func useHub(t *testing.T, o client.EnsureOptions) {
	t.Helper()
	old := hubConnect
	hubConnect = func() (client.EnsureOptions, error) { return o, nil }
	t.Cleanup(func() { hubConnect = old })
}

// noHub fails the test if a hook reaches for the hub.
func noHub(t *testing.T) {
	t.Helper()
	old := hubConnect
	hubConnect = func() (client.EnsureOptions, error) {
		t.Error("the hook contacted the hub")
		return client.EnsureOptions{}, nil
	}
	t.Cleanup(func() { hubConnect = old })
}

type hookRig struct {
	t    *testing.T
	hub  *hubrig.Hub
	repo *hubrig.Repo
	out  *syncBuf
}

// newHookRig is a registered repo and a hub that passes everything until a test scripts it.
func newHookRig(t *testing.T, o hubrig.Options) *hookRig {
	t.Helper()
	repo := hubrig.NewRepo(t, map[string]string{".idem.yml": hubrig.ValidConfig})
	repo.Register()
	h := hubrig.Start(t, o)
	useHub(t, fastEnsure(h.Sock))
	return &hookRig{t: t, hub: h, repo: repo, out: &syncBuf{}}
}

func (r *hookRig) app() *App {
	r.t.Helper()
	a, err := Open(r.repo.Dir, r.out)
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

// push runs the pre-push hook for the ref lines and returns its exit code.
func (r *hookRig) push(ctx context.Context, lines ...string) int {
	r.t.Helper()
	return r.app().PrePush(ctx, "origin", strings.NewReader(strings.Join(lines, "\n")+"\n"))
}

func branch(name, sha string) string {
	return "refs/heads/" + name + " " + sha + " refs/heads/" + name + " " + zeros
}

func (r *hookRig) waitRuns(n int) []api.Run {
	r.t.Helper()
	var runs []api.Run
	waitUntil(r.t, func() bool { runs = r.hub.Runs(); return len(runs) >= n })
	return runs
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting")
}

func hold(sha string, kind api.VerdictKind, detail string) (hubtest.Step, chan struct{}) {
	ch := make(chan struct{})
	return hubtest.Step{Hold: ch, Verdict: api.Verdict{Kind: kind, Reason: "r", Detail: detail}}, ch
}

func TestBranchPushReturnsBeforeTheRunEnds(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	sha := r.repo.Head()
	step, release := hold(sha, api.VerdictPass, "ok")
	defer close(release)
	r.hub.Worker.On(sha, step)

	start := time.Now()
	code := r.push(context.Background(), branch("feature-x", sha))
	if code != HookOK {
		t.Fatalf("exit %d\n%s", code, r.out)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the hook took %v; it must return once the run is on disk", d)
	}
	runs := r.waitRuns(1)
	if runs[0].Outcome != api.OutcomeNone || runs[0].Sha != sha || runs[0].Class != api.ClassNormal || runs[0].DefaultBranch {
		t.Errorf("run %+v", runs[0])
	}
	out := r.out.String()
	short := sha[:7]
	for _, want := range []string{"idem: started " + short + " (feature-x)", "run " + runs[0].ID, "the push goes ahead", "idem wait " + short} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestAQueuedBranchPushPrintsItsPlace(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	code := r.push(context.Background(), branch("feature-x", r.repo.Head()))
	if code != HookOK {
		t.Fatalf("exit %d\n%s", code, r.out)
	}
	if out := r.out.String(); !strings.Contains(out, "idem: queued "+r.repo.Head()[:7]+" (feature-x) · #1 in the queue") {
		t.Errorf("output:\n%s", out)
	}
}

// The sync gate wants every pushed branch to be HEAD. The hub reads only the tree, so each branch is its own run.
func TestEachPushedBranchIsOneRunAndNoneHasToBeHead(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	first := r.repo.Head()
	second := r.repo.Commit(map[string]string{"f": "1"})
	third := r.repo.Commit(map[string]string{"f": "2"}) // HEAD
	if third != r.repo.Head() {
		t.Fatal("setup")
	}
	r.hub.Engine.Pause()
	code := r.push(context.Background(), branch("one", first), branch("two", second))
	if code != HookOK {
		t.Fatalf("exit %d\n%s", code, r.out)
	}
	runs := r.waitRuns(2)
	if len(runs) != 2 || runs[0].Sha == runs[1].Sha {
		t.Fatalf("runs %+v", runs)
	}
}

func TestTagsAreNotGatedAndNeverReachTheHub(t *testing.T) {
	noHub(t)
	repo := hubrig.NewRepo(t, map[string]string{".idem.yml": hubrig.ValidConfig})
	repo.Register()
	a, err := Open(repo.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	line := "refs/tags/v1 " + repo.Head() + " refs/tags/v1 " + zeros + "\n"
	if code := a.PrePush(context.Background(), "origin", strings.NewReader(line)); code != HookOK {
		t.Fatalf("exit %d", code)
	}
}

func TestADeletedBranchGoesToTheHubAndPasses(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	if code := r.push(context.Background(), branch("gone", r.repo.Head())); code != HookOK {
		t.Fatalf("setup push: %d\n%s", code, r.out)
	}
	r.waitRuns(1)
	del := "(delete) " + zeros + " refs/heads/gone " + r.repo.Head()
	if code := r.push(context.Background(), del); code != HookOK {
		t.Fatalf("exit %d\n%s", code, r.out)
	}
	run := r.hub.Runs()[0]
	if run.Outcome != api.OutcomeCancelled {
		t.Errorf("the deleted branch's run is %q, want cancelled", run.Outcome)
	}
}

func TestADeletionPassesWhenTheHubIsDown(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Stop()
	del := "(delete) " + zeros + " refs/heads/gone " + r.repo.Head()
	if code := r.push(context.Background(), del); code != HookOK {
		t.Fatalf("a deletion gates nothing, exit %d\n%s", code, r.out)
	}
	if !strings.Contains(r.out.String(), "idem hub start") {
		t.Errorf("the output should say how to start the hub:\n%s", r.out)
	}
}

func TestADefaultBranchPushIsHeldUntilTheVerdict(t *testing.T) {
	cases := []struct {
		name   string
		steps  func(sha string) ([]hubtest.Step, chan struct{})
		code   int
		inText string
	}{
		{"pass", func(sha string) ([]hubtest.Step, chan struct{}) {
			s, ch := hold(sha, api.VerdictPass, "ok")
			return []hubtest.Step{s}, ch
		}, HookOK, "idem: passed"},
		{"failure", func(sha string) ([]hubtest.Step, chan struct{}) {
			s, ch := hold(sha, api.VerdictFailure, "failed: e2e")
			return []hubtest.Step{s}, ch
		}, HookFailed, "idem: FAILED"},
		{"not tested", func(sha string) ([]hubtest.Step, chan struct{}) {
			s, ch := hold(sha, api.VerdictNotTested, "e2e too slow")
			return []hubtest.Step{s, {Verdict: s.Verdict}}, ch // the second try ends it
		}, HookBusy, "idem: not tested"},
		{"error", func(sha string) ([]hubtest.Step, chan struct{}) {
			s, ch := hold(sha, api.VerdictError, "no image")
			return []hubtest.Step{s}, ch
		}, HookBusy, "idem: not tested"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newHookRig(t, hubrig.Options{})
			sha := r.repo.Head()
			steps, release := c.steps(sha)
			r.hub.Worker.On(sha, steps...)

			done := make(chan int, 1)
			go func() { done <- r.push(context.Background(), branch("main", sha)) }()
			waitUntil(t, func() bool { return strings.Contains(r.out.String(), "jobs started") })
			select {
			case code := <-done:
				t.Fatalf("the held push returned %d before the verdict:\n%s", code, r.out)
			case <-time.After(150 * time.Millisecond):
			}
			close(release)
			select {
			case code := <-done:
				if code != c.code {
					t.Errorf("exit %d, want %d\n%s", code, c.code, r.out)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("the push never ended:\n%s", r.out)
			}
			out := r.out.String()
			if !strings.Contains(out, "holding the push of "+sha[:7]+" (main)") || !strings.Contains(out, c.inText) {
				t.Errorf("output:\n%s", out)
			}
			run := r.hub.Runs()[0]
			if run.Class != api.ClassHeld || !run.DefaultBranch {
				t.Errorf("a default-branch push must be a held run: %+v", run)
			}
		})
	}
}

// Ctrl-C leaves the run in the hub: it is neither cancelled nor lost.
func TestInterruptingAHeldPushLeavesTheRunInTheHub(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	sha := r.repo.Head()
	step, release := hold(sha, api.VerdictPass, "ok")
	defer close(release)
	r.hub.Worker.On(sha, step)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- r.push(ctx, branch("main", sha)) }()
	waitUntil(t, func() bool { return strings.Contains(r.out.String(), "jobs started") })
	cancel()
	select {
	case code := <-done:
		if code != HookRefused {
			t.Errorf("exit %d, want %d", code, HookRefused)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hook ignored the interrupt")
	}
	if out := r.out.String(); !strings.Contains(out, "the run goes on in the hub") || !strings.Contains(out, "idem wait "+sha[:7]) {
		t.Errorf("output:\n%s", out)
	}
	if run := r.hub.Runs()[0]; run.Outcome != api.OutcomeNone {
		t.Errorf("the run ended: %+v", run)
	}
}

// A push of a commit the hub already has a run for joins that run: no second run, and a finished pass lets a held push
// go at once (plan 3.1: pushing again after it passed costs nothing).
func TestPushingTheSameShaAgainJoinsItsRun(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	sha := r.repo.Head()
	if code := r.push(context.Background(), branch("main", sha)); code != HookOK {
		t.Fatalf("first push: %d\n%s", code, r.out)
	}
	r.out.mu.Lock()
	r.out.b.Reset()
	r.out.mu.Unlock()
	if code := r.push(context.Background(), branch("main", sha)); code != HookOK {
		t.Fatalf("second push: %d\n%s", code, r.out)
	}
	if n := len(r.hub.Runs()); n != 1 {
		t.Errorf("%d runs for one sha", n)
	}
	if !strings.Contains(r.out.String(), "finished, pass") {
		t.Errorf("output:\n%s", r.out)
	}
}

func TestABranchPushOfAKnownShaSaysItAlreadyHasARun(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	sha := r.repo.Head()
	for i := 0; i < 2; i++ {
		if code := r.push(context.Background(), branch("feature-x", sha)); code != HookOK {
			t.Fatalf("push %d: %d\n%s", i, code, r.out)
		}
	}
	if n := len(r.hub.Runs()); n != 1 {
		t.Errorf("%d runs for one sha", n)
	}
	if !strings.Contains(r.out.String(), "already has run") {
		t.Errorf("output:\n%s", r.out)
	}
}

type refuser struct{ reason string }

func (v refuser) Validate(context.Context, api.Run) error { return api.Refuse("%s", v.reason) }

var _ server.Validator = refuser{}

func TestARefusedSubmissionCancelsThePushWithTheReason(t *testing.T) {
	r := newHookRig(t, hubrig.Options{Validator: refuser{".idem.yml at 3f1c2ab: no jobs"}})
	code := r.push(context.Background(), branch("feature-x", r.repo.Head()))
	if code != HookRefused {
		t.Fatalf("exit %d, want %d", code, HookRefused)
	}
	out := r.out.String()
	if !strings.Contains(out, "idem: .idem.yml at 3f1c2ab: no jobs; the push is cancelled (nothing ran)") {
		t.Errorf("output:\n%s", out)
	}
	if n := len(r.hub.Runs()); n != 0 {
		t.Errorf("a refused push made %d runs", n)
	}
}

func TestAnUnregisteredRepoIsRefusedByTheHub(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	// The repo opted in for the hook (idem.hub), but the hub's own view says otherwise.
	r.hub.Stop()
	h2 := hubrig.Start(t, hubrig.Options{Resolver: unregistered{}})
	useHub(t, fastEnsure(h2.Sock))
	code := r.push(context.Background(), branch("feature-x", r.repo.Head()))
	if code != HookRefused || !strings.Contains(r.out.String(), "idem hub add") {
		t.Errorf("exit %d\n%s", code, r.out)
	}
}

type unregistered struct{}

func (unregistered) Resolve(context.Context, api.SubmitRequest) (api.Run, error) {
	return api.Run{}, api.Refuse("this repo is not registered with the hub; run `idem hub add` in it")
}
func (unregistered) CommonDir(context.Context, string) (string, error) { return "", nil }

func TestNoSocketFailsClosed(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Stop() // the socket file goes with the listener
	code := r.push(context.Background(), branch("feature-x", r.repo.Head()))
	assertDown(t, code, r.out.String(), "idem hub start")
}

func TestAStaleSocketFailsClosed(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Stop()
	ln, err := net.Listen("unix", r.hub.Sock)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close() // the file stays and nobody listens
	code := r.push(context.Background(), branch("feature-x", r.repo.Head()))
	assertDown(t, code, r.out.String(), "idem hub start")
}

func TestAWedgedHubFailsClosedAndNamesRestart(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Stop()
	ln, err := net.Listen("unix", r.hub.Sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() }) // take the connection and say nothing
		}
	}()
	code := r.push(context.Background(), branch("feature-x", r.repo.Head()))
	assertDown(t, code, r.out.String(), "idem hub restart")
}

func assertDown(t *testing.T, code int, out string, want string) {
	t.Helper()
	if code != HookRefused {
		t.Errorf("exit %d, want %d (fail closed)", code, HookRefused)
	}
	for _, w := range []string{"this push is not gated and is cancelled", want, "IDEM_SYNC=1 git push"} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

type countRunner struct{ calls [][]string }

func (c *countRunner) Run(_ context.Context, name string, args ...string) error {
	c.calls = append(c.calls, append([]string{name}, args...))
	return nil
}

func TestTheHookStartsTheHubOnceThroughTheServiceCommand(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Stop()
	run := &countRunner{}
	o := fastEnsure(r.hub.Sock)
	o.Runner, o.Start = run, []string{"launchctl", "kickstart", "gui/501/dev.idem.hub"}
	useHub(t, o)
	code := r.push(context.Background(), branch("feature-x", r.repo.Head()))
	assertDown(t, code, r.out.String(), "idem hub start")
	if len(run.calls) != 1 {
		t.Errorf("start command ran %d times, want once", len(run.calls))
	}
}

// IDEM_SYNC=1 is today's synchronous gate: it never reaches the hub, and it still checks (a commit with a broken
// config does not pass).
func TestIdemSyncRunsTheSynchronousGate(t *testing.T) {
	t.Setenv("IDEM_SYNC", "1")
	noHub(t)
	repo := hubrig.NewRepo(t, map[string]string{".idem.yml": "version: 1\nnot_a_key: true\n"})
	repo.Register()
	var out syncBuf
	a, err := Open(repo.Dir, &out)
	if err != nil {
		t.Fatal(err)
	}
	line := branch("main", repo.Head()) + "\n"
	if code := a.PrePush(context.Background(), "origin", strings.NewReader(line)); code != HookRefused {
		t.Errorf("exit %d, want %d", code, HookRefused)
	}
	if !strings.Contains(out.String(), "idem: .idem.yml at") || !strings.Contains(out.String(), "the push is cancelled (nothing ran)") {
		t.Errorf("output:\n%s", &out)
	}
}

func TestARepoWithoutTheHubSettingKeepsTheSyncPath(t *testing.T) {
	noHub(t)
	repo := hubrig.NewRepo(t, map[string]string{".idem.yml": "version: 1\nnot_a_key: true\n"})
	var out syncBuf
	a, err := Open(repo.Dir, &out)
	if err != nil {
		t.Fatal(err)
	}
	line := branch("main", repo.Head()) + "\n"
	if code := a.PrePush(context.Background(), "origin", strings.NewReader(line)); code != HookRefused {
		t.Errorf("exit %d, want %d", code, HookRefused)
	}
	if !strings.Contains(out.String(), "idem: .idem.yml at") {
		t.Errorf("output:\n%s", &out)
	}
}

func TestHubModeNeedsTheRepoSettingAndNoSyncOverride(t *testing.T) {
	repo := hubrig.NewRepo(t, map[string]string{"a": "a"})
	a, err := Open(repo.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if a.HubMode() || a.HubEnabled() {
		t.Fatal("an unregistered repo is not in hub mode")
	}
	repo.Register()
	if !a.HubMode() || !a.HubEnabled() {
		t.Fatal("a registered repo is in hub mode")
	}
	t.Setenv("IDEM_SYNC", "1")
	if a.HubMode() {
		t.Error("IDEM_SYNC=1 turns hub mode off")
	}
	if !a.HubEnabled() {
		t.Error("the repo is still registered")
	}
}
