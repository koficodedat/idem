package cli

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
	"github.com/koficodedat/idem/internal/hub/service"
)

// doctorRig is a scratch home with, optionally, a service file, and a hub to ask.
type doctorRig struct {
	t    *testing.T
	home string
	env  hubDoctorEnv
	repo *hubrig.Repo
}

// newDoctorRig reaches the hub at sock, with a scratch home that has no service file yet.
func newDoctorRig(t *testing.T, sock string) *doctorRig {
	t.Helper()
	home, err := os.MkdirTemp("", "idr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	repo := hubrig.NewRepo(t, map[string]string{".idem.yml": hubrig.ValidConfig})
	repo.Register()
	return &doctorRig{t: t, home: home, repo: repo, env: hubDoctorEnv{
		Platform: service.Platform{GOOS: "darwin", Home: home, UID: 501},
		Tmp:      "/nonexistent-tmp",
		Opts:     client.Options{Socket: sock, HelloTimeout: 300 * time.Millisecond, Version: "0.5.0"},
		Repo:     repo.Dir, Now: time.Now,
	}}
}

// install writes a service file that runs bin.
func (r *doctorRig) install(bin string) {
	r.t.Helper()
	if _, err := service.Install(r.env.Platform, service.FileOptions{Binary: bin, LogPath: filepath.Join(r.home, "hub.log")}); err != nil {
		r.t.Fatal(err)
	}
}

// release is an executable that exists and is not in a temp directory: it stands in for an installed idem.
func (r *doctorRig) release() string { return "/bin/sh" }

func (r *doctorRig) checks() []check { return hubChecks(context.Background(), r.env) }

// find returns the check whose text contains part.
func find(t *testing.T, checks []check, part string) check {
	t.Helper()
	for _, c := range checks {
		if strings.Contains(c.what, part) {
			return c
		}
	}
	t.Fatalf("no check with %q in %+v", part, checks)
	return check{}
}

func mustBeProblem(t *testing.T, c check, fix string) {
	t.Helper()
	if c.ok || c.note {
		t.Errorf("%q should be a problem: %+v", c.what, c)
	}
	if !strings.Contains(c.fix, fix) {
		t.Errorf("%q: fix %q, want it to name %q", c.what, c.fix, fix)
	}
}

func TestEveryProblemHasAFix(t *testing.T) {
	r := newDoctorRig(t, filepath.Join(os.TempDir(), "idem-doctor-no-hub.sock"))
	for _, c := range r.checks() {
		if !c.ok && c.fix == "" {
			t.Errorf("%q is a problem without a fix", c.what)
		}
	}
}

func TestADownHubAndNoServiceFileAreProblemsNotCrashes(t *testing.T) {
	r := newDoctorRig(t, filepath.Join(os.TempDir(), "idem-doctor-no-hub.sock"))
	checks := r.checks()
	mustBeProblem(t, find(t, checks, "service file"), "idem hub install")
	mustBeProblem(t, find(t, checks, "hub answering"), "idem hub start")
	if len(checks) != 2 {
		t.Errorf("with the hub down only the checks that need no hub run: %+v", checks)
	}
}

func TestAWedgedHubNamesRestart(t *testing.T) {
	sock := filepath.Join(shortTemp(t), "hub.sock")
	ln, err := net.Listen("unix", sock)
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
			t.Cleanup(func() { c.Close() })
		}
	}()
	r := newDoctorRig(t, sock)
	mustBeProblem(t, find(t, r.checks(), "hub answering"), "idem hub restart")
}

func TestServiceFileChecks(t *testing.T) {
	r := newDoctorRig(t, filepath.Join(os.TempDir(), "idem-doctor-no-hub.sock"))
	r.install(r.release())
	if c := find(t, r.checks(), "service file"); !c.ok || !strings.Contains(c.what, "runs /bin/sh") {
		t.Errorf("a released idem: %+v", c)
	}
	r.install("/var/folders/xx/T/go-build123/b001/exe/idem")
	r.env.Tmp = "/var/folders/xx/T"
	mustBeProblem(t, find(t, r.checks(), "service file"), "released idem")
	r.install(filepath.Join(r.home, "gone", "idem"))
	mustBeProblem(t, find(t, r.checks(), "service file"), "idem hub install")
}

func TestAHealthyHubPassesEveryCheck(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Checks: func() []api.Check {
		return []api.Check{{Name: "docker", OK: true, Detail: "linux/arm64"}, {Name: "github-token", OK: true}}
	}})
	r := newDoctorRig(t, h.Sock)
	r.install(r.release())
	for _, c := range r.checks() {
		if !c.ok {
			t.Errorf("a healthy hub: %q is a problem: %s", c.what, c.problem)
		}
	}
	mustHaveCheck(t, r.checks(), "hub check docker", "hub answering", "no run of this repo is stuck")
}

// Leases from an idem older than the hub are a note: they show a binary still asking the old way.
func TestLeasesFromOlderIdemAreANote(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Version: "0.7.0"})
	r := newDoctorRig(t, h.Sock)
	r.install(r.release())
	for _, v := range []string{"0.6.0", "0.6.0", "0.7.0"} {
		h.Engine.OpenLease(api.LeaseRequest{Command: "lock x", Cwd: "/w/x", Class: api.LeaseLight, Version: v}, api.RepoRef{CommonDir: "/w/x/.git", Name: "x"}).Close()
	}
	c := find(t, r.checks(), "lease(s) since the hub started")
	if !c.note || !strings.Contains(c.what, "2 lease(s)") || !strings.Contains(c.what, "0.6.0: 2") || !strings.Contains(c.what, "hub's 0.7.0") {
		t.Errorf("check %+v", c)
	}
}

func TestLeasesFromTheHubsOwnVersionSayNothing(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Version: "0.7.0"})
	r := newDoctorRig(t, h.Sock)
	r.install(r.release())
	h.Engine.OpenLease(api.LeaseRequest{Command: "lock x", Cwd: "/w/x", Class: api.LeaseLight, Version: "0.7.0"}, api.RepoRef{CommonDir: "/w/x/.git", Name: "x"}).Close()
	for _, c := range r.checks() {
		if strings.Contains(c.what, "lease") {
			t.Errorf("unexpected check %+v", c)
		}
	}
}

func mustHaveCheck(t *testing.T, checks []check, parts ...string) {
	t.Helper()
	for _, p := range parts {
		find(t, checks, p)
	}
}

func TestTheHubsSelfChecksBecomeProblemsWithFixes(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Checks: func() []api.Check {
		return []api.Check{
			{Name: "docker", Detail: "cannot connect"},
			{Name: "docker-context", Detail: "the hub uses context alpha, a shell uses beta"},
			{Name: "github-token", Detail: "no GitHub token"},
			{Name: "disk-state", Detail: "0.5 GiB free"},
			{Name: "something-new", Detail: "odd"},
		}
	}})
	r := newDoctorRig(t, h.Sock)
	r.install(r.release())
	checks := r.checks()
	mustBeProblem(t, find(t, checks, "hub check docker"), "Docker Desktop")
	mustBeProblem(t, find(t, checks, "hub check docker-context"), "docker context use")
	mustBeProblem(t, find(t, checks, "hub check github-token"), "gh auth login")
	mustBeProblem(t, find(t, checks, "hub check disk-state"), "free disk space")
	mustBeProblem(t, find(t, checks, "hub check something-new"), "idem hub logs")
}

// A paused hub is a problem with the fix for its cause, and no restart: it resumes by itself when the cause clears. A hub
// that dispatches is a pass.
func TestAPausedHubIsAProblemThatResumesByItself(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Checks: func() []api.Check {
		return []api.Check{
			{Name: "dispatch-docker", Detail: "paused since 14:00:00: Docker is not answering. Queued runs wait on disk"},
			{Name: "dispatch-disk", Detail: "paused since 14:00:00: low disk (1.4 GiB free). Queued runs wait on disk"},
			{Name: "dispatch-unknown", Detail: "health unknown: a volume does not answer"},
			{Name: "dispatch", OK: true, Detail: "starting runs"},
		}
	}})
	r := newDoctorRig(t, h.Sock)
	r.install(r.release())
	checks := r.checks()
	mustBeProblem(t, find(t, checks, "hub check dispatch-unknown"), "volume that hangs")
	dock := find(t, checks, "hub check dispatch-docker")
	mustBeProblem(t, dock, "Docker Desktop")
	disk := find(t, checks, "hub check dispatch-disk")
	mustBeProblem(t, disk, "free disk space")
	for _, c := range []check{dock, disk} {
		if strings.Contains(c.fix, "restart") || !strings.Contains(c.fix, "by itself") {
			t.Errorf("the fix %q should say that the hub resumes by itself, with no restart", c.fix)
		}
		if !strings.Contains(c.problem, "Queued runs wait") {
			t.Errorf("the problem %q lost the hub's words", c.problem)
		}
	}
	if c := find(t, checks, "hub check dispatch (starting runs)"); !c.ok {
		t.Errorf("a hub that dispatches is a pass: %+v", c)
	}
}

func TestANewerCLIGetsASkewNote(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Version: "0.5.0"})
	r := newDoctorRig(t, h.Sock)
	r.env.Opts.Version = "0.5.1"
	c := find(t, r.checks(), "the hub runs 0.5.0, this is 0.5.1")
	if !c.note || !c.ok {
		t.Errorf("skew is a note: %+v", c)
	}
}

func TestAHubOfAnotherProtocolIsAProblem(t *testing.T) {
	sock := filepath.Join(shortTemp(t), "hub.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/hello", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Hello{Proto: api.Proto + 1, Version: "9.0.0"})
	})
	hs := &http.Server{Handler: mux}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	r := newDoctorRig(t, sock)
	mustBeProblem(t, find(t, r.checks(), "hub answering"), "brew upgrade")
}

// submit sends the repo's HEAD to the hub as a run on branch.
func (r *doctorRig) submit(h *hubrig.Hub, branch string) api.Run {
	r.t.Helper()
	c, err := client.Dial(context.Background(), client.Options{Socket: h.Sock})
	if err != nil {
		r.t.Fatal(err)
	}
	resp, err := c.Submit(context.Background(), api.SubmitRequest{RepoPath: r.repo.Dir, Sha: r.repo.Head(), Ref: "refs/heads/" + branch, Remotes: []string{"origin"}})
	if err != nil {
		r.t.Fatal(err)
	}
	return resp.Run
}

func TestAPostBacklogIsANote(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{})
	r := newDoctorRig(t, h.Sock)
	h.GitHub.Unknown = map[string]bool{r.repo.Head(): true} // GitHub does not have the commit yet
	run := r.submit(h, "feature-x")
	waitFor10s(t, func() bool { got, _ := h.Engine.Get(run.ID); return got.Outcome == api.OutcomePass })
	c := find(t, r.checks(), "status post(s) wait to reach GitHub")
	if !c.note {
		t.Errorf("the backlog is a note: %+v", c)
	}
}

// A run done for over an hour whose result was never posted keeps the merge blocked: doctor says so.
func TestARunDoneForAnHourWithoutAPostIsAProblem(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{})
	r := newDoctorRig(t, h.Sock)
	h.GitHub.Unknown = map[string]bool{r.repo.Head(): true}
	run := r.submit(h, "feature-x")
	waitFor10s(t, func() bool { got, _ := h.Engine.Get(run.ID); return got.Outcome == api.OutcomePass })
	r.env.Now = func() time.Time { return h.Clock.Now().Add(30 * time.Minute) }
	for _, c := range r.checks() {
		if strings.Contains(c.what, "run "+run.ID) {
			t.Errorf("30 minutes is not stuck yet: %+v", c)
		}
	}
	r.env.Now = func() time.Time { return h.Clock.Now().Add(2 * time.Hour) }
	c := find(t, r.checks(), "run "+run.ID)
	mustBeProblem(t, c, "gh auth status")
	if !strings.Contains(c.problem, "idem status is not posted") {
		t.Errorf("problem %q", c.problem)
	}
}

func TestAQueuedRunOlderThanSixHoursWithNothingRunningIsAProblem(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{})
	r := newDoctorRig(t, h.Sock)
	h.Engine.Pause()
	run := r.submit(h, "feature-x")
	r.env.Now = func() time.Time { return h.Clock.Now().Add(5 * time.Hour) }
	for _, c := range r.checks() {
		if strings.Contains(c.what, "run "+run.ID) {
			t.Errorf("5 hours is not stuck yet: %+v", c)
		}
	}
	r.env.Now = func() time.Time { return h.Clock.Now().Add(7 * time.Hour) }
	c := find(t, r.checks(), "run "+run.ID)
	mustBeProblem(t, c, "idem hub restart")
	if !strings.Contains(c.problem, "nothing running") {
		t.Errorf("problem %q", c.problem)
	}
}

// An old queued run is not stuck while the hub is working on something.
func TestAQueuedRunIsNotStuckWhileSomethingRuns(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{})
	r := newDoctorRig(t, h.Sock)
	step, release := holdStep(api.VerdictPass, "ok")
	defer close(release)
	h.Worker.On(r.repo.Head(), step)
	r.submit(h, "busy")
	waitFor10s(t, func() bool { return h.Runs()[0].State == api.StateRunning })
	h.Engine.Pause()
	r.repo.Commit(map[string]string{"f": "1"})
	queued := r.submit(h, "waiting")
	r.env.Now = func() time.Time { return h.Clock.Now().Add(7 * time.Hour) }
	for _, c := range r.checks() {
		if strings.Contains(c.what, "run "+queued.ID) {
			t.Errorf("something is running, so the queue is not standing still: %+v", c)
		}
	}
}

// The real doctor adds the hub lines only in a repo that sends its pushes to the hub.
func TestDoctorAddsHubChecksOnlyInHubRepos(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	r.hub.Stop()
	t.Setenv("IDEM_CONFIG_DIR", t.TempDir())
	_, out, _ := r.run("doctor")
	if !strings.Contains(out, "hub answering") || !strings.Contains(out, "idem hub start") {
		t.Errorf("a hub repo:\n%s", out)
	}
	r.repo.Git("config", "--unset", "idem.hub")
	_, out, _ = r.run("doctor")
	if strings.Contains(out, "hub answering") || strings.Contains(out, "hub service file") {
		t.Errorf("a repo outside the hub must not get hub lines:\n%s", out)
	}
}
