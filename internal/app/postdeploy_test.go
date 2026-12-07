package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/postdeploy"
	"github.com/koficodedat/idem/internal/record"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/sched"
)

// Post-deploy wiring tests: real git (a bare remote reached through url.insteadOf), GitHub as an httptest server,
// and a fake workspace in place of Docker.

const targetConfig = `version: 1
image:
  ref: ghcr.io/o/r-ci
  index: DIGEST
  platforms: {linux/arm64: DIGEST}
limits: {queue: 7s}
jobs:
  a: {steps: [{run: 'test -z "$BASE"'}]}
  e2e: {post-deploy: true, needs: [a], steps: [{run: 'true'}]}
post-deploy:
  production:
    on: push
    url: https://example.dev
    env: {BASE: "{url}", SHORT: "{sha7}"}
    legacy-context: e2e-production
    steps:
      - match: {run: 'true'}
      - jobs: [e2e]
  preview:
    on: pull_request
    url: https://pr-{pr}.example.dev
    env: {BASE: "{url}", NUM: "{pr}"}
    legacy-context: e2e-preview
    hint: see the runbook
    steps:
      - jobs: [e2e]
      - match: {run: 'true'}
  brief:
    on: push
    url: https://example.dev
    timeout: 1s
    steps:
      - match: {run: 'true'}
      - jobs: [e2e]
  staging:
    on: push
    url: https://staging.example.dev
    timeout: 2s
    steps:
      - match: {health: {path: /health}}
`

// targetHub is GitHub for one repository o/r with one open pull request, #7, whose head is sha.
type targetHub struct {
	mu        sync.Mutex
	sha       string
	ownerType string
	delay     time.Duration // each status post takes this long
	comments  []any         // pull request #7's comments, oldest first
	posts     []map[string]string
	inflight  int
	most      int // the most status posts in flight at once
	srv       *httptest.Server
}

func newTargetHub(t *testing.T, sha string) *targetHub {
	h := &targetHub{sha: sha, ownerType: "User"}
	pull := map[string]any{"number": 7, "state": "open", "head": map[string]any{"sha": sha},
		"base": map[string]any{"ref": "main", "repo": map[string]any{"full_name": "o/r"}}}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(p, "/repos/o/r/statuses/"):
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			h.mu.Lock()
			h.inflight++
			h.most = max(h.most, h.inflight)
			d := h.delay
			h.mu.Unlock()
			time.Sleep(d)
			h.mu.Lock()
			h.inflight--
			h.posts = append(h.posts, body)
			id := 100 + len(h.posts)
			h.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		case p == "/repos/o/r":
			h.mu.Lock()
			typ := h.ownerType
			h.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"owner": map[string]any{"type": typ}})
		case p == "/repos/o/r/commits/"+sha+"/pulls":
			_ = json.NewEncoder(w).Encode([]any{pull})
		case p == "/repos/o/r/commits/"+sha+"/statuses":
			// The posts, newest first, then the idem status the pull_request guard trusts.
			at := time.Now().UTC().Format(time.RFC3339)
			var list []any
			h.mu.Lock()
			for i := len(h.posts) - 1; i >= 0; i-- {
				list = append(list, map[string]any{"id": 101 + i, "context": h.posts[i]["context"],
					"state": h.posts[i]["state"], "created_at": at})
			}
			h.mu.Unlock()
			list = append(list, map[string]any{"id": 1, "context": "idem", "state": "success",
				"created_at": at, "creator": map[string]any{"login": "o"}})
			_ = json.NewEncoder(w).Encode(list)
		case p == "/repos/o/r/pulls/7":
			_ = json.NewEncoder(w).Encode(pull)
		case p == "/repos/o/r/issues/7/comments" && r.URL.Query().Get("page") == "1":
			h.mu.Lock()
			list := append([]any{}, h.comments...)
			h.mu.Unlock()
			_ = json.NewEncoder(w).Encode(list)
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// sent is each status post as "<context> <state>".
func (h *targetHub) sent() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, p := range h.posts {
		out = append(out, p["context"]+" "+p["state"])
	}
	return out
}

// fakeTarget is the target's workspace: every job and script passes unless onJobs says otherwise.
type fakeTarget struct {
	mu     sync.Mutex
	opts   []runner.Options // what each open was given
	onJobs func(ctx context.Context, o runner.Options)
	closed bool
}

func (f *fakeTarget) open(_ context.Context, o runner.Options) (jobSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opts = append(f.opts, o)
	return &fakeSession{f: f, o: o}, nil
}

func (f *fakeTarget) options(t *testing.T) runner.Options {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.opts) != 1 {
		t.Fatalf("the workspace was opened %d times, want once", len(f.opts))
	}
	return f.opts[0]
}

type fakeSession struct {
	f *fakeTarget
	o runner.Options
}

func (s *fakeSession) RunJobs(ctx context.Context, names []string) (*runner.Result, error) {
	if s.f.onJobs != nil {
		s.f.onJobs(ctx, s.o)
	}
	res := &runner.Result{OK: true}
	for _, n := range names {
		res.Jobs = append(res.Jobs, runner.JobResult{Name: n, OK: true})
	}
	return res, nil
}

func (s *fakeSession) RunScript(_ context.Context, name, _ string) runner.JobResult {
	return runner.JobResult{Name: name, OK: true}
}

func (s *fakeSession) RunScriptPoll(ctx context.Context, name, script string) runner.JobResult {
	return s.RunScript(ctx, name, script)
}

func (s *fakeSession) ShowScript(runner.JobResult) {}

func (s *fakeSession) ReadFile(context.Context, string) ([]byte, error) {
	return nil, errors.New("no files here")
}

func (s *fakeSession) Close() {
	s.f.mu.Lock()
	s.f.closed = true
	s.f.mu.Unlock()
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// targetRepo is a clone whose origin is github.com/o/r, with config committed and pushed to main. It returns
// the work tree and its HEAD. The user config turns the scheduler off.
func targetRepo(t *testing.T, config string) (string, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("IDEM_TRUSTED", "")
	_ = os.MkdirAll(filepath.Join(tmp, "config", "idem"), 0o755)
	if err := os.WriteFile(filepath.Join(tmp, "config", "idem", "config.yml"), []byte("scheduler: off\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	remote, work := filepath.Join(tmp, "remote.git"), filepath.Join(tmp, "work")
	if out, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	_ = os.MkdirAll(work, 0o755)
	gitIn(t, work, "init", "-q", "-b", "main")
	gitIn(t, work, "config", "user.email", "t@example.com")
	gitIn(t, work, "config", "user.name", "t")
	gitIn(t, work, "config", "commit.gpgsign", "false")
	gitIn(t, work, "remote", "add", "origin", "https://github.com/o/r.git")
	gitIn(t, work, "config", "url."+remote+".insteadOf", "https://github.com/o/r.git")
	if err := os.WriteFile(filepath.Join(work, ".idem.yml"), []byte(strings.ReplaceAll(config, "DIGEST", fakeDigest)), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", ".idem.yml")
	gitIn(t, work, "commit", "-q", "-m", "config")
	gitIn(t, work, "push", "-q", "origin", "main")
	return work, gitIn(t, work, "rev-parse", "HEAD")
}

// targetApp is an App on work whose GitHub is hub and whose workspace is fake.
func targetApp(t *testing.T, work string, hub *targetHub, fake *fakeTarget) (*App, *bytes.Buffer) {
	t.Helper()
	out := &bytes.Buffer{}
	a, err := Open(work, out)
	if err != nil {
		t.Fatal(err)
	}
	a.Docker = &docker.CLI{Bin: "/nonexistent/docker"}
	a.GitHub = &github.Client{BaseURL: hub.srv.URL, Token: "t"}
	a.openSession = fake.open
	return a, out
}

func onlyRun(t *testing.T, a *App, sha string) record.Run {
	t.Helper()
	runs, err := a.Store.Runs(sha)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs %+v err %v, want one", runs, err)
	}
	return runs[0]
}

// A guard that fails posts nothing, opens no workspace, writes no record and exits 2 with what to do and the hint.
func TestPostDeployFailedGuardPostsNothing(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub, fake := newTargetHub(t, sha), &fakeTarget{}
	a, out := targetApp(t, work, hub, fake)
	if err := os.WriteFile(filepath.Join(work, "stray.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Exit != 2 || !strings.Contains(res.Outcome.Reason, "uncommitted") {
		t.Errorf("outcome %+v, want exit 2 naming the uncommitted change", res.Outcome)
	}
	if got := hub.sent(); len(got) != 0 {
		t.Errorf("a failed guard posted %v", got)
	}
	if len(fake.opts) != 0 {
		t.Error("a failed guard opened the workspace")
	}
	if runs, _ := a.Store.Runs(sha); len(runs) != 0 {
		t.Errorf("a failed guard wrote %+v", runs)
	}
	if !strings.Contains(out.String(), "uncommitted") || !strings.Contains(out.String(), "hint: see the runbook") {
		t.Errorf("output lacks the reason or the hint:\n%s", out)
	}
}

// A green pull_request target posts pending then success on idem/preview and on its legacy context, records the
// attempt as a post-deploy run and never as a pass. The trusted login is the user who owns the repo, as verify
// resolves it (IDEM_TRUSTED is empty here). The workspace gets the target env, expanded, and the target's clock.
func TestPostDeployGreenPostsPendingThenSuccessUnderBothContexts(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub, fake := newTargetHub(t, sha), &fakeTarget{}
	a, out := targetApp(t, work, hub, fake)
	res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Exit != 0 {
		t.Fatalf("outcome %+v, want exit 0", res.Outcome)
	}
	if !strings.Contains(out.String(), "will post idem/preview and e2e-preview") {
		t.Errorf("the contexts it posts are not listed:\n%s", out)
	}
	want := []string{"idem/preview pending", "e2e-preview pending", "idem/preview success", "e2e-preview success"}
	if got := hub.sent(); !slices.Equal(got, want) {
		t.Errorf("posts %v, want %v", got, want)
	}
	hub.mu.Lock()
	for i, p := range hub.posts {
		if p["target_url"] != "https://pr-7.example.dev" {
			t.Errorf("post %d (%s) has target_url %q, want the target's url", i, p["context"], p["target_url"])
		}
	}
	if d := hub.posts[2]["description"]; !strings.Contains(d, "post-deploy=preview") || hub.posts[3]["description"] != d {
		t.Errorf("success descriptions %q and %q", d, hub.posts[3]["description"])
	}
	hub.mu.Unlock()

	rec := onlyRun(t, a, sha)
	if rec.Kind != record.KindPostDeploy || rec.Target != "preview" || !rec.OK || rec.Mode != record.ModeContainer || len(rec.Failed) != 0 {
		t.Errorf("run record %+v", rec)
	}
	wantSteps := []record.StepRec{{Kind: "jobs", Name: "e2e", OK: true}, {Kind: "match", Name: "run", OK: true}}
	for i := range rec.Steps {
		rec.Steps[i].Ms = 0
	}
	if !slices.Equal(rec.Steps, wantSteps) {
		t.Errorf("steps %+v, want %+v", rec.Steps, wantSteps)
	}
	if res.Run.ID != rec.ID {
		t.Errorf("outcome run %q, record %q", res.Run.ID, rec.ID)
	}
	if a.Store.ReadPass(sha) != nil {
		t.Error("a target wrote a pass record")
	}
	if l, _ := a.Store.LatestFull(sha); l != nil {
		t.Errorf("a target's run is the latest full run: %+v", l)
	}

	o := fake.options(t)
	wantEnv := map[string]string{"BASE": "https://pr-7.example.dev", "NUM": "7"}
	if len(o.Env) != len(wantEnv) || o.Env["BASE"] != wantEnv["BASE"] || o.Env["NUM"] != wantEnv["NUM"] {
		t.Errorf("env %v, want %v", o.Env, wantEnv)
	}
	if o.RunLimit >= 0 || o.Native || o.Pause == nil || o.Sha != sha || o.RunID != rec.ID {
		t.Errorf("options: RunLimit %v Native %v Pause set %v Sha %s RunID %s", o.RunLimit, o.Native, o.Pause != nil, o.Sha, o.RunID)
	}
	if o.LogDir != a.Store.LogsDir(sha, rec.ID) {
		t.Errorf("logs in %s, want %s", o.LogDir, a.Store.LogsDir(sha, rec.ID))
	}
	if o.Monitor == nil || o.Monitor.Queue != 7*time.Second {
		t.Errorf("monitor %+v, want the repo's limits.queue of 7s", o.Monitor)
	}
	if !fake.closed {
		t.Error("the workspace was not closed")
	}
}

// An organization that lists no trusted logins cannot vouch for the idem status: the guard refuses.
func TestPostDeployOrganizationWithoutTrustedLoginsRefuses(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub, fake := newTargetHub(t, sha), &fakeTarget{}
	hub.ownerType = "Organization"
	a, _ := targetApp(t, work, hub, fake)
	res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Exit != 2 || !strings.Contains(res.Outcome.Reason, "IDEM_TRUSTED") || len(hub.sent()) != 0 {
		t.Errorf("outcome %+v posts %v, want exit 2 naming IDEM_TRUSTED and no post", res.Outcome, hub.sent())
	}
	if r := res.Outcome.Reason; !strings.Contains(r, "export IDEM_TRUSTED=login1,login2") || strings.Contains(r, "repository variable") {
		t.Errorf("reason %q: it must name the shell, not an Actions variable", r)
	}
	t.Setenv("IDEM_TRUSTED", "o")
	if res, _ := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview"}); res == nil || res.Outcome.Exit != 0 {
		t.Errorf("with IDEM_TRUSTED=o: %+v", res)
	}
}

// A push target posts under its own context and its legacy one, and expands {sha7} in its env. Its HEAD is
// origin/main, so its own config is the default branch's.
func TestPostDeployPushTargetEnv(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub, fake := newTargetHub(t, sha), &fakeTarget{}
	a, out := targetApp(t, work, hub, fake)
	res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "production"})
	if err != nil || res.Outcome.Exit != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if !strings.Contains(out.String(), "will post idem/production and e2e-production") || strings.Contains(out.String(), "not declared") {
		t.Errorf("contexts note:\n%s", out)
	}
	o := fake.options(t)
	if o.Env["BASE"] != "https://example.dev" || o.Env["SHORT"] != sha[:7] {
		t.Errorf("env %v", o.Env)
	}
	want := []string{"idem/production pending", "e2e-production pending", "idem/production success", "e2e-production success"}
	if got := hub.sent(); !slices.Equal(got, want) {
		t.Errorf("posts %v, want %v", got, want)
	}
}

// pullRepo is targetRepo with base on origin/main and a branch on top of it whose .idem.yml is head. An empty base
// leaves no .idem.yml on origin/main. It returns the work tree and the branch's HEAD.
func pullRepo(t *testing.T, base, head string) (string, string) {
	t.Helper()
	work, _ := targetRepo(t, targetConfig)
	if base == "" {
		gitIn(t, work, "rm", "-q", ".idem.yml")
	} else if err := os.WriteFile(filepath.Join(work, ".idem.yml"), []byte(strings.ReplaceAll(base, "DIGEST", fakeDigest)), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "commit", "-q", "-a", "--allow-empty", "-m", "base")
	gitIn(t, work, "push", "-q", "origin", "main")
	gitIn(t, work, "switch", "-q", "-c", "feature")
	if err := os.WriteFile(filepath.Join(work, ".idem.yml"), []byte(strings.ReplaceAll(head, "DIGEST", fakeDigest)), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", ".idem.yml")
	gitIn(t, work, "commit", "-q", "--allow-empty", "-m", "head")
	return work, gitIn(t, work, "rev-parse", "HEAD")
}

// A pull request's .idem.yml is its author's, so a pull_request target posts its legacy context only when
// origin/main's config declares the same one for the same target, in any case. Otherwise it posts only
// idem/<target>, says why, and still passes.
func TestPostDeployPullRequestLegacyContextNeedsTheDefaultBranch(t *testing.T) {
	declares := func(legacy string) string {
		return strings.Replace(targetConfig, "legacy-context: e2e-preview", legacy, 1)
	}
	asPush := strings.NewReplacer("on: pull_request", "on: push", "https://pr-{pr}.example.dev", "https://example.dev", "NUM: \"{pr}\"", "NUM: x").Replace(targetConfig)
	both := []string{"idem/preview pending", "e2e-preview pending", "idem/preview success", "e2e-preview success"}
	mainOnly := []string{"idem/preview pending", "idem/preview success"}
	ignored := "legacy-context e2e-preview is not declared for target preview on origin/main"
	for _, tc := range []struct {
		name, base string
		posts      []string
		note       string
	}{
		{"same", targetConfig, both, "will post idem/preview and e2e-preview"},
		{"none", declares(""), mainOnly, ignored},
		{"different", declares("legacy-context: e2e-other"), mainOnly, ignored},
		{"other case", declares("legacy-context: E2E-Preview"), []string{"idem/preview pending", "E2E-Preview pending", "idem/preview success", "E2E-Preview success"}, "will post idem/preview and E2E-Preview"},
		{"other trigger", asPush, mainOnly, ignored},
		{"unparsable", "version: [\n", mainOnly, ignored},
		{"missing", "", mainOnly, ignored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, sha := pullRepo(t, tc.base, targetConfig)
			hub, fake := newTargetHub(t, sha), &fakeTarget{}
			a, out := targetApp(t, work, hub, fake)
			res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview"})
			if err != nil || res.Outcome.Exit != 0 {
				t.Fatalf("%+v %v\n%s", res, err, out)
			}
			if got := hub.sent(); !slices.Equal(got, tc.posts) {
				t.Errorf("posts %v, want %v", got, tc.posts)
			}
			if !strings.Contains(out.String(), tc.note) {
				t.Errorf("output lacks %q:\n%s", tc.note, out)
			}
			if len(tc.posts) == 2 && !strings.Contains(out.String(), "will post idem/preview\n") {
				t.Errorf("the contexts note does not say only idem/preview:\n%s", out)
			}
		})
	}
}

// Time spent waiting for a lock or the machine does not count against the target's timeout: the workspace's
// Pause is the target clock's.
func TestPostDeployPausedTimeIsNotCounted(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub := newTargetHub(t, sha)
	fake := &fakeTarget{onJobs: func(_ context.Context, o runner.Options) {
		resume := o.Pause()
		time.Sleep(1300 * time.Millisecond) // past the 1s timeout of brief
		resume()
	}}
	a, _ := targetApp(t, work, hub, fake)
	res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "brief"})
	if err != nil || res.Outcome.Exit != 0 {
		t.Fatalf("outcome %+v err %v, want exit 0: paused time counted", res, err)
	}
}

// laneConfig has a limits.run far shorter than its heavy post-deploy job. Target late runs the job after the gate
// point; target early runs it first, so it is the run's first admission and waits for nothing but the lane.
const laneConfig = `version: 1
image:
  ref: ghcr.io/o/r-ci
  index: DIGEST
  platforms: {linux/arm64: DIGEST}
limits: {run: 100ms, queue: 1s}
jobs:
  a: {steps: [{run: 'true'}]}
  e2e: {post-deploy: true, heavy: true, steps: [{run: 'sleep 0.5'}]}
post-deploy:
  late:
    on: push
    url: https://example.dev
    steps:
      - match: {run: 'true'}
      - jobs: [e2e]
  early:
    on: push
    url: https://example.dev
    steps:
      - jobs: [e2e]
      - match: {run: 'true'}
`

// nativeOpen opens the target's workspace as a real session whose jobs run on the host: the app's own options, no
// Docker.
func nativeOpen(ctx context.Context, o runner.Options) (jobSession, error) {
	o.Native = true
	s, err := runner.Open(ctx, o)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Design §4.8.5, §4.9: limits.run does not apply to a target. Its job runs five times past limits.run and passes; with
// a run clock, the deadline would have ended the target at 100ms.
func TestPostDeployHasNoRunLimit(t *testing.T) {
	work, sha := targetRepo(t, laneConfig)
	hub := newTargetHub(t, sha)
	a, out := targetApp(t, work, hub, &fakeTarget{})
	a.openSession = nativeOpen
	res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "late"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"idem/late pending", "idem/late success"}
	if got := hub.sent(); res.Outcome.Exit != 0 || !slices.Equal(got, want) {
		t.Fatalf("outcome %+v posts %v, want exit 0 and %v\n%s", res.Outcome, got, want, out)
	}
}

// Design §4.8.5, §4.9: in enforce a heavy target job waits in the heavy lane, and the repo's limits.queue bounds the
// wait. Another repo's e2e holds the lane for good: the target posts error "not tested: machine busy" and exits 3.
func TestPostDeployHeavyJobWaitsInTheLaneThenMachineBusy(t *testing.T) {
	work, sha := targetRepo(t, laneConfig)
	if err := os.WriteFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "idem", "config.yml"), []byte("scheduler: enforce\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hub := newTargetHub(t, sha)
	a, out := targetApp(t, work, hub, &fakeTarget{})
	a.openSession = nativeOpen
	mem := int64(8 << 30)
	a.sample = func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: mem}, VMCap: sched.Pool{CPU: 12, Mem: mem}, MemPressure: 2}, nil
	}
	h, err := sched.Store{Dir: filepath.Join(a.StateDir, "sched")}.RegisterLane(
		lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef", Job: "e2e"}, sched.OnHost, sched.Heavy, 1<<30, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Release)
	start := time.Now()
	res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "early"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"idem/early pending", "idem/early error"}
	if got := hub.sent(); res.Outcome.Exit != 3 || !slices.Equal(got, want) {
		t.Fatalf("outcome %+v posts %v, want exit 3 and %v\n%s", res.Outcome, got, want, out)
	}
	hub.mu.Lock()
	desc := hub.posts[1]["description"]
	hub.mu.Unlock()
	if !strings.HasSuffix(desc, " post-deploy=early not tested: machine busy") {
		t.Errorf("description %q", desc)
	}
	if took := time.Since(start); took < time.Second || !strings.Contains(res.Outcome.Reason, "heavy lane behind gamma e2e") {
		t.Errorf("after %s: reason %q, want a wait of limits.queue (1s) for the heavy lane", took, res.Outcome.Reason)
	}
	if rec := onlyRun(t, a, sha); rec.OK || len(rec.Failed) != 0 {
		t.Errorf("record %+v", rec)
	}
}

// Ctrl-C during a step still posts the final error: the posts do not use the cancelled context.
func TestPostDeployCancelStillPostsTheError(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub := newTargetHub(t, sha)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &fakeTarget{onJobs: func(context.Context, runner.Options) { cancel() }}
	a, _ := targetApp(t, work, hub, fake)
	res, err := a.PostDeploy(ctx, PostDeployOptions{Target: "production"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"idem/production pending", "e2e-production pending", "idem/production error", "e2e-production error"}
	if got := hub.sent(); res.Outcome.Exit != 2 || !slices.Equal(got, want) {
		t.Errorf("exit %d posts %v, want 2 and %v", res.Outcome.Exit, got, want)
	}
	if rec := onlyRun(t, a, sha); rec.OK || rec.Kind != record.KindPostDeploy {
		t.Errorf("record %+v", rec)
	}
}

// --url replaces the url, may be plain http, still runs every step and posts nothing.
func TestPostDeployURLOverridePostsNothing(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub, fake := newTargetHub(t, sha), &fakeTarget{}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			fmt.Fprintf(w, `{"sha":%q}`, sha)
			return
		}
		http.NotFound(w, r)
	}))
	defer site.Close()
	a, _ := targetApp(t, work, hub, fake)
	res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "staging", URL: site.URL})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Exit != 0 || res.Outcome.State != "" {
		t.Errorf("outcome %+v, want exit 0 with nothing posted", res.Outcome)
	}
	if got := hub.sent(); len(got) != 0 {
		t.Errorf("--url posted %v", got)
	}
	if rec := onlyRun(t, a, sha); !rec.OK || rec.Target != "staging" {
		t.Errorf("record %+v", rec)
	}
}

// Two attempts on one sha overlap, but their posts never interleave: each post (both contexts) holds the sha's
// post lock, and only the post, so neither attempt waits for the other to finish. Both post pending before either
// ends, so the older one is superseded: it posts no final status and exits 2, and the newer one's success stands.
func TestPostDeployConcurrentPostsAreSerialized(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub := newTargetHub(t, sha)
	hub.delay = 60 * time.Millisecond
	var arrived sync.WaitGroup
	arrived.Add(2)
	both := make(chan struct{})
	go func() { arrived.Wait(); close(both) }()
	overlapped := make(chan bool, 2)
	meet := func(context.Context, runner.Options) {
		arrived.Done()
		select {
		case <-both:
			overlapped <- true
		case <-time.After(5 * time.Second):
			overlapped <- false
		}
	}
	var wg sync.WaitGroup
	results := make([]*PostDeployOutcome, 2)
	for i := range 2 {
		a, _ := targetApp(t, work, hub, &fakeTarget{onJobs: meet})
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "production"})
			if err != nil {
				t.Error(err)
			}
			results[i] = res
		}()
	}
	wg.Wait()
	for range 2 {
		if !<-overlapped {
			t.Error("the attempts never ran at once: the post lock is held across an attempt")
		}
	}
	exits := map[int]int{}
	for i, r := range results {
		if r == nil {
			t.Fatalf("attempt %d: no outcome", i)
		}
		exits[r.Outcome.Exit]++
		if r.Outcome.Exit == 2 && !strings.Contains(r.Outcome.Reason, "superseded by a newer attempt") {
			t.Errorf("attempt %d: %+v", i, r)
		}
	}
	if exits[0] != 1 || exits[2] != 1 {
		t.Errorf("exits %v, want one 0 and one 2", exits)
	}
	hub.mu.Lock()
	most := hub.most
	hub.mu.Unlock()
	if most != 1 {
		t.Errorf("%d status posts were in flight at once, want 1", most)
	}
	got := hub.sent()
	if len(got) != 6 || got[4] != "idem/production success" {
		t.Fatalf("posts %v, want two pending pairs, then one success pair", got)
	}
	for i := 0; i < len(got); i += 2 { // each post is the pair, together
		state := strings.Fields(got[i])[1]
		if got[i] != "idem/production "+state || got[i+1] != "e2e-production "+state {
			t.Errorf("posts %d-%d are %q, %q: a pair was split", i, i+1, got[i], got[i+1])
		}
	}
}

func TestPostDeployTargetsInFileOrder(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	a, _ := targetApp(t, work, newTargetHub(t, sha), &fakeTarget{})
	names, err := a.PostDeployTargets(sha)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"production", "preview", "brief", "staging"}; !slices.Equal(names, want) {
		t.Errorf("targets %v, want %v", names, want)
	}
}

func TestPostDeployUnknownTargetNamesTheKnownOnes(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub := newTargetHub(t, sha)
	a, _ := targetApp(t, work, hub, &fakeTarget{})
	_, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "nope"})
	if err == nil || !strings.Contains(err.Error(), "production, preview, brief, staging") {
		t.Errorf("err %v, want the known targets named", err)
	}
	gitIn(t, work, "remote", "set-url", "origin", "https://example.com/o/r.git")
	if _, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "production"}); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Errorf("err %v, want origin named as not a GitHub repository", err)
	}
	if got := hub.sent(); len(got) != 0 {
		t.Errorf("posted %v", got)
	}
}

// An ordinary run never sees a target's env (design §4.9): job a fails if BASE is set.
func TestOrdinaryRunNeverGetsTheTargetEnv(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	a, _ := targetApp(t, work, newTargetHub(t, sha), &fakeTarget{})
	out, err := a.Run(context.Background(), RunOptions{Sha: sha, Native: true})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Result.OK || len(out.Result.Jobs) != 1 || out.Result.Jobs[0].Name != "a" {
		t.Errorf("result %+v, want job a alone and green", out.Result)
	}
}

// Fetch updates the remote-tracking ref even when the remote has no fetch refspec configured.
func TestTargetGitFetchUpdatesTheTrackingRef(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	a, err := Open(work, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	g := targetGit{a.Repo}
	// Another clone pushes a new commit to main.
	other := filepath.Join(t.TempDir(), "other")
	gitIn(t, filepath.Dir(other), "clone", "-q", filepath.Join(filepath.Dir(work), "remote.git"), other)
	gitIn(t, other, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "next")
	gitIn(t, other, "push", "-q", "origin", "main")
	next := gitIn(t, other, "rev-parse", "HEAD")

	gitIn(t, work, "config", "--unset-all", "remote.origin.fetch")
	if err := g.Fetch(context.Background(), "origin", "main"); err != nil {
		t.Fatal(err)
	}
	got, err := g.RevParse("origin/main")
	if err != nil || got != next {
		t.Errorf("origin/main = %s (%v), want %s (was %s)", got, err, next, sha)
	}
	if ok, err := g.IsAncestor(sha, next); !ok || err != nil {
		t.Errorf("IsAncestor(old, new) = %v %v", ok, err)
	}
	if ok, err := g.IsAncestor(next, sha); ok || err != nil {
		t.Errorf("IsAncestor(new, old) = %v %v", ok, err)
	}
	if b, err := g.Branch(); b != "main" || err != nil {
		t.Errorf("branch %q %v", b, err)
	}
	for _, f := range []string{"one.txt", "two.txt"} {
		_ = os.WriteFile(filepath.Join(work, f), []byte(f), 0o644)
	}
	if n, err := g.Dirty(); n != 2 || err != nil {
		t.Errorf("dirty %d %v, want 2", n, err)
	}
	gitIn(t, work, "checkout", "-q", "--detach")
	if b, err := g.Branch(); b != "" || err != nil {
		t.Errorf("detached: branch %q %v, want empty", b, err)
	}
}

// A remote that never answers must not hold a fetch forever: it stops at its own bound, or when ctx ends. The
// remote's helper outlives the killed git and holds its output open, so this also checks that is cut off.
func TestTargetGitFetchStopsWhenTheRemoteStalls(t *testing.T) {
	work, _ := targetRepo(t, targetConfig)
	a, err := Open(work, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "config", "protocol.ext.allow", "always")
	gitIn(t, work, "remote", "add", "stalled", "ext::sh -c exec% sleep% 20")
	g := targetGit{a.Repo}
	for _, c := range []struct {
		name  string
		bound time.Duration
		ctx   func() (context.Context, context.CancelFunc)
		says  string
	}{
		{"its own bound", 300 * time.Millisecond, func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}, "no answer from stalled"},
		{"ctx ends", time.Minute, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 300*time.Millisecond)
		}, "deadline exceeded"},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer func(d time.Duration) { fetchTimeout = d }(fetchTimeout)
			fetchTimeout = c.bound
			ctx, cancel := c.ctx()
			defer cancel()
			start := time.Now()
			err := g.Fetch(ctx, "stalled", "main")
			if took := time.Since(start); took > 8*time.Second {
				t.Errorf("fetch took %s", took)
			}
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("err %v, want it to say %q", err, c.says)
			}
		})
	}
}

// statusPosts records PostStatusURL calls and serves them back from Statuses, newest first, as GitHub does.
type statusPosts struct {
	mu       sync.Mutex
	posts    []string // "<context> <state> <target url>"
	statuses []github.Status
	readErr  error // Statuses fails with this when set
}

func (p *statusPosts) PostStatusURL(_ context.Context, _, _, _, state, _, statusContext, targetURL string) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.posts = append(p.posts, statusContext+" "+state+" "+targetURL)
	id := int64(100 + len(p.statuses))
	// Every status in the same second, as two quick posts would be: the id orders them.
	p.statuses = append([]github.Status{{ID: id, Context: statusContext, State: state,
		CreatedAt: time.Unix(1_700_000_000, 0)}}, p.statuses...)
	return id, nil
}

func (p *statusPosts) Statuses(context.Context, string, string, string) ([]github.Status, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.readErr != nil {
		return nil, p.readErr
	}
	return slices.Clone(p.statuses), nil
}

func (p *statusPosts) sent() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.posts)
}

// Two attempts on one commit: the older one's final status, posted after the newer one's pending, is refused and
// posts nothing under either context, so a stale result never becomes the newest. The newer one's posts.
func TestTargetPostRefusesASupersededAttempt(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	a, err := Open(work, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	s := postdeploySubject("o", "r", sha)
	tg := &config.Target{Name: "preview", LegacyContext: "e2e-preview"}
	for _, final := range []string{"success", "failure", "error"} {
		t.Run(final, func(t *testing.T) {
			p := &statusPosts{}
			older := a.targetPost(context.Background(), p, s, tg, "https://x.dev")
			newer := a.targetPost(context.Background(), p, s, tg, "https://x.dev")
			if err := older("pending", "d"); err != nil {
				t.Fatal(err)
			}
			if err := newer("pending", "d"); err != nil {
				t.Fatal(err)
			}
			before := len(p.sent())
			err := older(final, "d")
			if !errors.Is(err, postdeploy.ErrSuperseded) {
				t.Fatalf("older %s: err %v, want ErrSuperseded", final, err)
			}
			if got := p.sent()[before:]; len(got) != 0 {
				t.Errorf("older %s posted %v", final, got)
			}
			if err := newer(final, "d"); err != nil {
				t.Fatal(err)
			}
			want := []string{"idem/preview " + final + " https://x.dev", "e2e-preview " + final + " https://x.dev"}
			if got := p.sent()[before:]; !slices.Equal(got, want) {
				t.Errorf("newer %s posted %v, want %v", final, got, want)
			}
		})
	}
}

// A final post that cannot read the commit's statuses, to check for a newer attempt, posts nothing: it fails
// closed, and the error is not mistaken for a newer attempt.
func TestTargetPostFailsClosedWhenStatusesCannotBeRead(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	a, err := Open(work, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	p := &statusPosts{}
	post := a.targetPost(context.Background(), p, postdeploySubject("o", "r", sha),
		&config.Target{Name: "preview", LegacyContext: "e2e-preview"}, "https://x.dev")
	if err := post("pending", "d"); err != nil {
		t.Fatal(err)
	}
	p.readErr = errors.New("502 bad gateway")
	err = post("success", "d")
	if err == nil || errors.Is(err, postdeploy.ErrSuperseded) || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err %v, want the read error", err)
	}
	if want := []string{"idem/preview pending https://x.dev", "e2e-preview pending https://x.dev"}; !slices.Equal(p.sent(), want) {
		t.Errorf("posts %v, want %v", p.sent(), want)
	}
}

// Whatever the config says, a target posts only under idem/<name> and a valid legacy context: never under idem
// itself or another target's context.
func TestTargetPostRefusesAnyOtherContext(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	a, err := Open(work, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	s := postdeploySubject("o", "r", sha)
	for _, legacy := range []string{"idem", "idem/production", "IDEM", "bad context"} {
		p := &statusPosts{}
		err := a.targetPost(context.Background(), p, s, &config.Target{Name: "preview", LegacyContext: legacy}, "https://x.dev")("pending", "d")
		if err == nil || len(p.posts) != 0 {
			t.Errorf("legacy-context %q: err %v, posts %v; want a refusal and no post", legacy, err, p.posts)
		}
	}
	p := &statusPosts{}
	if err := a.targetPost(context.Background(), p, s, &config.Target{Name: "preview", LegacyContext: "e2e-preview"}, "https://x.dev")("pending", "d"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"idem/preview pending https://x.dev", "e2e-preview pending https://x.dev"}; !slices.Equal(p.posts, want) {
		t.Errorf("posts %v, want %v", p.posts, want)
	}
}

// movingHead is the repository's Git, with HEAD reading as each of heads in turn (the last one from then on).
type movingHead struct {
	postdeploy.Git
	mu    sync.Mutex
	heads []string
}

func (g *movingHead) Head() (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	h := g.heads[0]
	if len(g.heads) > 1 {
		g.heads = g.heads[1:]
	}
	return h, nil
}

// HEAD read for the config and the workspace must be the commit the guards checked and the status is posted for.
func TestPostDeployRefusesWhenHeadMovesWhileStarting(t *testing.T) {
	work, first := targetRepo(t, targetConfig)
	gitIn(t, work, "commit", "-q", "--allow-empty", "-m", "next")
	gitIn(t, work, "push", "-q", "origin", "main")
	next := gitIn(t, work, "rev-parse", "HEAD")
	hub, fake := newTargetHub(t, next), &fakeTarget{}
	a, _ := targetApp(t, work, hub, fake)
	a.repoGit = &movingHead{Git: targetGit{a.Repo}, heads: []string{first, next}}
	res, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "production"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Exit != 2 || !strings.Contains(res.Outcome.Reason, "HEAD moved") {
		t.Errorf("outcome %+v, want exit 2 saying HEAD moved", res.Outcome)
	}
	if got := hub.sent(); len(got) != 0 || len(fake.opts) != 0 {
		t.Errorf("posts %v, workspace opened %d times; want neither", got, len(fake.opts))
	}
}

// The hint is printed on every non-zero exit once the target is known, also when the workspace cannot open.
func TestPostDeployPrintsTheHintWhenTheWorkspaceFails(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	hub := newTargetHub(t, sha)
	a, out := targetApp(t, work, hub, &fakeTarget{})
	a.openSession = func(context.Context, runner.Options) (jobSession, error) {
		return nil, errors.New("Docker isn't answering")
	}
	if _, err := a.PostDeploy(context.Background(), PostDeployOptions{Target: "preview"}); err == nil {
		t.Fatal("no error")
	}
	if !strings.Contains(out.String(), "hint: see the runbook") {
		t.Errorf("no hint in:\n%s", out)
	}
	if got := hub.sent(); len(got) != 0 {
		t.Errorf("posted %v", got)
	}
}

func postdeploySubject(owner, repo, sha string) postdeploy.Subject {
	return postdeploy.Subject{Owner: owner, Repo: repo, Sha: sha, On: "push"}
}
