package postdeploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/status"
	"github.com/koficodedat/idem/internal/ui"
	"github.com/koficodedat/idem/internal/userconfig"
)

// fakeJobs is a Jobber. Jobs named in failing fail; script decides each RunScript call (nil: exit 0).
type fakeJobs struct {
	mu      sync.Mutex
	failing map[string]bool
	result  func(names []string) (*runner.Result, error)
	script  func(name string, n int) runner.JobResult
	files   map[string][]byte
	batches [][]string
	scripts []string // the names passed to RunScript, in order
	reads   int
	shown   []string // the scripts ShowScript showed
}

func (f *fakeJobs) RunJobs(_ context.Context, names []string) (*runner.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches = append(f.batches, names)
	if f.result != nil {
		return f.result(names)
	}
	res := &runner.Result{OK: true}
	for _, n := range names {
		r := runner.JobResult{Name: n, OK: !f.failing[n], Exit: exitCode(0)}
		if !r.OK {
			r.Reason, r.Exit = "exit 1", exitCode(1)
			res.OK = false
		}
		res.Jobs = append(res.Jobs, r)
	}
	return res, nil
}

// exitCode is a job's own exit code. A job fails by itself only with a non-zero one (sched.Judge).
func exitCode(n int) *int { return &n }

func (f *fakeJobs) RunScript(_ context.Context, name, _ string) runner.JobResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts = append(f.scripts, name)
	if f.script != nil {
		return f.script(name, len(f.scripts))
	}
	return runner.JobResult{Name: name, OK: true}
}

// RunScriptPoll counts as a RunScript call; ShowScript records what the view would show.
func (f *fakeJobs) RunScriptPoll(ctx context.Context, name, script string) runner.JobResult {
	return f.RunScript(ctx, name, script)
}

func (f *fakeJobs) ShowScript(r runner.JobResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shown = append(f.shown, r.Name)
}

func (f *fakeJobs) ReadFile(_ context.Context, rel string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	b, ok := f.files[rel]
	if !ok {
		return nil, fmt.Errorf("reading %s: no such file", rel)
	}
	return b, nil
}

func (f *fakeJobs) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.batches) + len(f.scripts) + f.reads
}

// fakeSite is the hosted site: a page per URL; any other URL answers 404.
type fakeSite struct {
	mu     sync.Mutex
	pages  map[string]string
	status map[string]int
	gets   []string
}

func (s *fakeSite) Get(_ context.Context, u string) (int, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets = append(s.gets, u)
	if code, ok := s.status[u]; ok {
		return code, nil, nil
	}
	if p, ok := s.pages[u]; ok {
		return 200, []byte(p), nil
	}
	return 404, nil, nil
}

func (s *fakeSite) count(u string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, g := range s.gets {
		if g == u {
			n++
		}
	}
	return n
}

// runAPI answers the GitHub reads a target makes. head is the pull request head Recheck sees.
type runAPI struct {
	API
	runs     []github.Run
	comments []github.Comment
	head     string
}

func (a *runAPI) RunsForCommit(context.Context, string, string, string) ([]github.Run, error) {
	return a.runs, nil
}
func (a *runAPI) IssueComments(context.Context, string, string, int) ([]github.Comment, error) {
	return a.comments, nil
}
func (a *runAPI) Pull(context.Context, string, string, int) (github.Pull, error) {
	p := github.Pull{State: "open"}
	p.Head.Sha = a.head
	return p, nil
}

// postLog records the statuses posted. fail makes a post of that state fail.
type postLog struct {
	posts []string // "state desc"
	fail  map[string]error
}

func (p *postLog) post(state, desc string) error {
	if err := p.fail[state]; err != nil {
		return err
	}
	p.posts = append(p.posts, state+" "+desc)
	return nil
}

func (p *postLog) states() []string {
	var out []string
	for _, s := range p.posts {
		out = append(out, strings.SplitN(s, " ", 2)[0])
	}
	return out
}

type rig struct {
	in     Input
	jobs   *fakeJobs
	site   *fakeSite
	api    *runAPI
	git    *fakeGit
	log    *postLog
	out    *bytes.Buffer
	sleeps []time.Duration
}

const (
	tree      = "cccccccccccccccccccccccccccccccccccccccc"
	assetPage = `<script src="/assets/index-ab12.js"></script>`
	entryFile = "dist/index.html"
)

func entryMatch() *config.Entry { return &config.Entry{File: entryFile, Pattern: entryPattern} }

func previewTarget() *config.Target {
	return &config.Target{
		Name: "preview", On: "pull_request", URL: "https://pr-{pr}.example.dev", Timeout: time.Hour,
		Hint: "see the runbook",
		Steps: []config.TargetStep{
			{Kind: config.KindWait, Wait: &config.Wait{Workflow: "ci.yml"}},
			{Kind: config.KindWait, Wait: previewComment()},
			{Kind: config.KindJobs, Jobs: []string{"build"}},
			{Kind: config.KindMatch, Match: &config.Match{Entry: entryMatch(), Health: &config.Health{Path: "/api/health", Field: "sha"}}},
			{Kind: config.KindJobs, Jobs: []string{"e2e-hosted"}},
		},
	}
}

func previewComment() *config.Wait {
	return &config.Wait{Comment: "Preview (commit {sha7})", Author: config.Logins{bot}}
}

func productionTarget() *config.Target {
	return &config.Target{
		Name: "production", On: "push", URL: "https://example.dev", Timeout: time.Hour, Hint: "see the runbook",
		Steps: []config.TargetStep{
			{Kind: config.KindWait, Wait: &config.Wait{Workflow: "deploy.yml"}},
			{Kind: config.KindJobs, Jobs: []string{"build"}},
			{Kind: config.KindMatch, Match: &config.Match{Entry: entryMatch()}},
			{Kind: config.KindJobs, Jobs: []string{"e2e-hosted"}},
		},
	}
}

func newRig(t *config.Target) *rig {
	r := &rig{
		jobs: &fakeJobs{failing: map[string]bool{}, files: map[string][]byte{entryFile: []byte(assetPage)}},
		site: &fakeSite{pages: map[string]string{}, status: map[string]int{}},
		api:  &runAPI{head: shaA},
		git:  &fakeGit{refs: map[string]string{"origin/main": shaA}},
		log:  &postLog{fail: map[string]error{}},
		out:  &bytes.Buffer{},
	}
	subject := Subject{Owner: "o", Repo: "r", Sha: shaA, On: t.On}
	base := t.URL
	if t.On == "pull_request" {
		subject.PR = 7
		base = "https://pr-7.example.dev"
		r.api.runs = []github.Run{run(1, ".github/workflows/ci.yml", "pull_request", "completed", "success")}
		r.api.comments = []github.Comment{by(bot, "Preview (commit aaaaaaa) is ready")}
		r.site.pages[base+"/api/health"] = `{"sha":"aaaaaaa"}`
	} else {
		r.api.runs = []github.Run{run(1, ".github/workflows/deploy.yml", "push", "completed", "success")}
	}
	r.site.pages[base+"/"] = assetPage
	now := time.Unix(0, 0)
	r.in = Input{
		Target: t, Name: t.Name, Subject: subject, Tree: tree, Version: "0.1.0",
		API: r.api, Hosted: r.site, Jobs: r.jobs, Clock: NewClock(t.Timeout, nil),
		Poll: Poll{
			Now: func() time.Time { return now },
			Sleep: func(ctx context.Context, d time.Duration) error {
				r.sleeps = append(r.sleeps, d)
				now = now.Add(d)
				return ctx.Err()
			},
		},
		Guards: GuardInput{Git: r.git, API: r.api, Target: t, Owner: "o", Repo: "r", DefaultBranch: "main"},
		Post:   r.log.post,
		Out:    r.out,
	}
	return r
}

// realSleeps makes each poll take a millisecond of real time, so a short real clock can run out.
func (r *rig) realSleeps(timeout time.Duration) {
	r.in.Clock = NewClock(timeout, nil)
	r.in.Poll.Sleep = func(ctx context.Context, d time.Duration) error {
		r.sleeps = append(r.sleeps, d)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
			return nil
		}
	}
}

func wantStates(t *testing.T, l *postLog, want ...string) {
	t.Helper()
	if got := l.states(); !slices.Equal(got, want) {
		t.Fatalf("posted %v, want %v (%q)", got, want, l.posts)
	}
}

// lastDesc parses the last description posted.
func lastDesc(t *testing.T, l *postLog) status.Target {
	t.Helper()
	if len(l.posts) == 0 {
		t.Fatal("nothing posted")
	}
	desc := strings.SplitN(l.posts[len(l.posts)-1], " ", 2)[1]
	st, ok := status.ParseTarget(desc)
	if !ok {
		t.Fatalf("description %q does not parse", desc)
	}
	return st
}

func TestRunPreviewHappyPath(t *testing.T) {
	r := newRig(previewTarget())
	o := Run(context.Background(), r.in)
	if o.Exit != 0 || o.State != "success" {
		t.Fatalf("outcome %+v\n%s", o, r.out)
	}
	wantStates(t, r.log, "pending", "success")
	if p, _ := status.ParseTarget(strings.SplitN(r.log.posts[0], " ", 2)[1]); p.State != "pending" || p.Tree != tree || p.Name != "preview" {
		t.Errorf("pending description %q", r.log.posts[0])
	}
	if st := lastDesc(t, r.log); st.Version != "0.1.0" || st.Name != "preview" || st.Tree != tree {
		t.Errorf("success description %+v", st)
	}
	if fmt.Sprint(r.jobs.batches) != "[[build] [e2e-hosted]]" {
		t.Errorf("batches %v", r.jobs.batches)
	}
	if r.site.count("https://pr-7.example.dev/") != 1 || r.site.count("https://pr-7.example.dev/api/health") != 1 {
		t.Errorf("gets %v", r.site.gets)
	}
	var kinds []string
	for _, s := range o.Steps {
		if !s.OK {
			t.Errorf("step %+v not ok", s)
		}
		kinds = append(kinds, s.Kind)
	}
	if !slices.Equal(kinds, []string{"wait", "wait", "jobs", "match", "jobs"}) {
		t.Errorf("steps %+v", o.Steps)
	}
	if o.Steps[2].Name != "build" || o.Steps[3].Name != "entry+health" {
		t.Errorf("step names %+v", o.Steps)
	}
	if strings.Contains(r.out.String(), "see the runbook") {
		t.Error("hint printed on success")
	}
}

func TestRunProductionHappyPath(t *testing.T) {
	r := newRig(productionTarget())
	o := Run(context.Background(), r.in)
	if o.Exit != 0 || o.State != "success" || len(o.Steps) != 4 {
		t.Fatalf("outcome %+v\n%s", o, r.out)
	}
	wantStates(t, r.log, "pending", "success")
	if r.site.count("https://example.dev/") != 1 {
		t.Errorf("gets %v", r.site.gets)
	}
	if !slices.Equal(r.git.fetched, []string{"origin/main"}) {
		t.Errorf("recheck fetched %v", r.git.fetched)
	}
}

func TestRunStepTimesUseThePollClock(t *testing.T) {
	r := newRig(productionTarget())
	r.api.runs = nil
	calls := 0
	api := &stepAPI{runAPI: r.api, runs: func() []github.Run {
		if calls++; calls < 3 {
			return nil
		}
		return []github.Run{run(1, ".github/workflows/deploy.yml", "push", "completed", "success")}
	}}
	r.in.API, r.in.Guards.API = api, api
	o := Run(context.Background(), r.in)
	if o.Exit != 0 {
		t.Fatalf("outcome %+v", o)
	}
	if o.Steps[0].Ms != 20000 {
		t.Errorf("wait took %d ms, want 20000 (two 10 s polls)", o.Steps[0].Ms)
	}
	if !slices.Equal(r.sleeps, []time.Duration{10 * time.Second, 10 * time.Second}) {
		t.Errorf("sleeps %v, want two of 10s", r.sleeps)
	}
	if st := lastDesc(t, r.log); st.Seconds != 20 {
		t.Errorf("seconds %d, want 20", st.Seconds)
	}
}

type stepAPI struct {
	*runAPI
	runs func() []github.Run
}

func (a *stepAPI) RunsForCommit(context.Context, string, string, string) ([]github.Run, error) {
	return a.runs(), nil
}

// The gate point: build fails before the last wait or match, so nothing is known about the site.
func TestRunJobBeforeGateIsError(t *testing.T) {
	r := newRig(previewTarget())
	r.jobs.failing["build"] = true
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" {
		t.Fatalf("outcome %+v", o)
	}
	wantStates(t, r.log, "pending", "error")
	if st := lastDesc(t, r.log); st.Reason != "build failed" {
		t.Errorf("reason %q", st.Reason)
	}
	if len(r.jobs.batches) != 1 {
		t.Errorf("ran on after the failure: %v", r.jobs.batches)
	}
	if !strings.Contains(r.out.String(), "see the runbook") {
		t.Error("hint not printed")
	}
}

func TestRunJobAfterGateIsFailure(t *testing.T) {
	r := newRig(previewTarget())
	r.jobs.failing["e2e-hosted"] = true
	o := Run(context.Background(), r.in)
	if o.Exit != 1 || o.State != "failure" || !slices.Equal(o.Failed, []string{"e2e-hosted"}) {
		t.Fatalf("outcome %+v", o)
	}
	wantStates(t, r.log, "pending", "failure")
	if st := lastDesc(t, r.log); !slices.Equal(st.Failed, []string{"e2e-hosted"}) {
		t.Errorf("failed %v", st.Failed)
	}
	if !strings.Contains(r.out.String(), "see the runbook") {
		t.Error("hint not printed")
	}
}

// A job the step did not name, pulled in through needs, says nothing about the site: error, not failure.
func TestRunPulledInJobAfterGateIsError(t *testing.T) {
	r := newRig(previewTarget())
	r.jobs.result = func(names []string) (*runner.Result, error) {
		if !slices.Equal(names, []string{"e2e-hosted"}) {
			return &runner.Result{OK: true}, nil
		}
		return &runner.Result{Jobs: []runner.JobResult{
			{Name: "build", Reason: "exit 1", Exit: exitCode(1)},
			{Name: "e2e-hosted", Skipped: true, Reason: "needs build"},
		}}, nil
	}
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" {
		t.Fatalf("outcome %+v", o)
	}
	if st := lastDesc(t, r.log); st.Reason != "build failed" {
		t.Errorf("reason %q", st.Reason)
	}
}

// A named job, or a run step, that idem could not run after the gate point (no log, Docker failing to start it)
// says nothing about the site: error, not failure. A named job that did run and fail still makes a failure.
func TestRunJobThatCouldNotRunIsNotTested(t *testing.T) {
	notRun := runner.JobResult{Name: "e2e-hosted", Reason: "open e2e-hosted.log: permission denied", NotTested: true}
	for _, c := range []struct {
		name   string
		setup  func(*rig)
		exit   int
		state  string
		failed []string
	}{
		{"named job", func(r *rig) {
			r.jobs.result = func(names []string) (*runner.Result, error) {
				if !slices.Equal(names, []string{"e2e-hosted"}) {
					return &runner.Result{OK: true}, nil
				}
				return &runner.Result{Jobs: []runner.JobResult{notRun}}, nil
			}
		}, 2, "error", nil},
		{"named job beside one that failed", func(r *rig) {
			r.in.Target.Steps[4].Jobs = []string{"e2e-hosted", "smoke"}
			r.jobs.result = func(names []string) (*runner.Result, error) {
				if !slices.Contains(names, "e2e-hosted") {
					return &runner.Result{OK: true}, nil
				}
				return &runner.Result{Jobs: []runner.JobResult{notRun, {Name: "smoke", Reason: "exit 1", Exit: exitCode(1)}}}, nil
			}
		}, 1, "failure", []string{"smoke"}},
		{"run step", func(r *rig) {
			r.in.Target.Steps = append(r.in.Target.Steps, config.TargetStep{Kind: config.KindRun, Run: "./smoke.sh"})
			r.jobs.script = func(name string, _ int) runner.JobResult {
				return runner.JobResult{Name: name, Reason: "docker run failed (exit 125)", NotTested: true}
			}
		}, 2, "error", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(previewTarget())
			c.setup(r)
			o := Run(context.Background(), r.in)
			if o.Exit != c.exit || o.State != c.state || !slices.Equal(o.Failed, c.failed) {
				t.Fatalf("outcome %+v", o)
			}
			if c.state == "error" && !strings.Contains(lastDesc(t, r.log).Reason, "could not run") {
				t.Errorf("status reason %q", lastDesc(t, r.log).Reason)
			}
		})
	}
}

// When the named job itself failed, the failure lists it alone, not what it pulled in.
func TestRunFailureListsOnlyNamedJobs(t *testing.T) {
	r := newRig(previewTarget())
	r.jobs.result = func(names []string) (*runner.Result, error) {
		if !slices.Equal(names, []string{"e2e-hosted"}) {
			return &runner.Result{OK: true}, nil
		}
		return &runner.Result{Jobs: []runner.JobResult{
			{Name: "build", Reason: "exit 1", Exit: exitCode(1)},
			{Name: "e2e-hosted", Reason: "exit 1", Exit: exitCode(1)},
		}}, nil
	}
	o := Run(context.Background(), r.in)
	if o.Exit != 1 || o.State != "failure" || !slices.Equal(o.Failed, []string{"e2e-hosted"}) {
		t.Fatalf("outcome %+v", o)
	}
}

func TestRunRunStepFailures(t *testing.T) {
	for _, c := range []struct {
		name  string
		at    int // where the run step goes
		exit  int
		state string
	}{
		{"before the gate", 0, 2, "error"},
		{"after the gate", 4, 1, "failure"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tg := productionTarget()
			tg.Steps = slices.Insert(tg.Steps, c.at, config.TargetStep{Kind: config.KindRun, Run: "./smoke.sh"})
			r := newRig(tg)
			r.jobs.script = func(name string, _ int) runner.JobResult {
				return runner.JobResult{Name: name + "-2", Reason: "exit 1", Exit: exitCode(1)}
			}
			o := Run(context.Background(), r.in)
			if o.Exit != c.exit || o.State != c.state {
				t.Fatalf("outcome %+v", o)
			}
			if c.state == "failure" && !slices.Equal(o.Failed, []string{"run"}) {
				t.Errorf("failed %v, want [run]", o.Failed)
			}
			want := fmt.Sprintf("run-%d", c.at+1)
			if !slices.Equal(r.jobs.scripts, []string{want}) {
				t.Errorf("scripts %v, want [%s]", r.jobs.scripts, want)
			}
			if last := o.Steps[len(o.Steps)-1]; last.Kind != "run" || last.Name != "run" || last.OK {
				t.Errorf("step %+v: labeled by what was passed, not the renamed result", last)
			}
		})
	}
}

func TestRunMatchNeverMatches(t *testing.T) {
	r := newRig(productionTarget())
	r.realSleeps(100 * time.Millisecond)
	r.site.pages["https://example.dev/"] = `<script src="/assets/index-zz99.js"></script>`
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" {
		t.Fatalf("outcome %+v", o)
	}
	wantStates(t, r.log, "pending", "error")
	reason := lastDesc(t, r.log).Reason
	if !strings.Contains(reason, `hosted serves "index-zz99.js"`) {
		t.Errorf("reason %q lacks the last answer", reason)
	}
	if !strings.Contains(o.Reason, "newer commit") {
		t.Errorf("on: push, the reason %q should say a newer commit may have deployed", o.Reason)
	}
	if n := r.site.count("https://example.dev/"); n < 2 {
		t.Errorf("polled %d times", n)
	}
	if r.jobs.reads != 1 {
		t.Errorf("read the entry file %d times, want once", r.jobs.reads)
	}
	for _, d := range r.sleeps {
		if d != 5*time.Second {
			t.Fatalf("match polled every %s, want 5s", d)
		}
	}
	if slices.ContainsFunc(r.jobs.batches, func(b []string) bool { return b[0] == "e2e-hosted" }) {
		t.Error("ran a job after a failed match")
	}
}

func TestRunMatchHealthURLIsConcatenated(t *testing.T) {
	tg := productionTarget()
	tg.Steps[2].Match = &config.Match{Health: &config.Health{Path: "//other.example/x", Field: "sha"}}
	r := newRig(tg)
	r.site.pages["https://example.dev//other.example/x"] = `{"sha":"` + shaA + `"}`
	o := Run(context.Background(), r.in)
	if o.Exit != 0 {
		t.Fatalf("outcome %+v (gets %v)", o, r.site.gets)
	}
}

// A target URL with a query: the entry page and the health path go into its path, and the query stays.
func TestRunMatchURLKeepsTheQueryAfterThePath(t *testing.T) {
	tg := productionTarget()
	tg.URL = "https://example.dev/preview?slot=blue"
	tg.Steps[2].Match.Health = &config.Health{Path: "/api/health", Field: "sha"}
	r := newRig(tg)
	r.site.pages["https://example.dev/preview/?slot=blue"] = assetPage
	r.site.pages["https://example.dev/preview/api/health?slot=blue"] = `{"sha":"` + shaA + `"}`
	r.realSleeps(50 * time.Millisecond)
	o := Run(context.Background(), r.in)
	if o.Exit != 0 {
		t.Fatalf("outcome %+v (gets %v)", o, r.site.gets)
	}
}

func TestHostedURL(t *testing.T) {
	for _, c := range []struct{ target, path, want string }{
		{"https://example.dev", "/", "https://example.dev/"},
		{"https://example.dev/", "/api/health", "https://example.dev/api/health"},
		{"https://example.dev/preview?slot=blue", "/api/health", "https://example.dev/preview/api/health?slot=blue"},
		{"https://example.dev/preview/?slot=blue", "/", "https://example.dev/preview/?slot=blue"},
		{"https://example.dev/preview#top", "/", "https://example.dev/preview/"},
		{"https://example.dev?slot=blue", "/api/health?v=2", "https://example.dev/api/health?v=2&slot=blue"},
		{"https://example.dev?slot=blue", "/h#part", "https://example.dev/h?slot=blue#part"},
		{"https://example.dev", "//other.example/x", "https://example.dev//other.example/x"},
	} {
		if got := hostedURL(c.target, c.path); got != c.want {
			t.Errorf("hostedURL(%q, %q) = %q, want %q", c.target, c.path, got, c.want)
		}
	}
}

func TestRunMatchRunRetries(t *testing.T) {
	tg := productionTarget()
	tg.Steps[2].Match = &config.Match{Run: "./check.sh"}
	r := newRig(tg)
	r.jobs.script = func(name string, n int) runner.JobResult {
		return runner.JobResult{Name: name, OK: n >= 3, Reason: "exit 1", Exit: exitCode(1)}
	}
	o := Run(context.Background(), r.in)
	if o.Exit != 0 {
		t.Fatalf("outcome %+v", o)
	}
	if !slices.Equal(r.jobs.scripts, []string{"match-3", "match-3", "match-3"}) {
		t.Errorf("scripts %v", r.jobs.scripts)
	}
	if !slices.Equal(r.sleeps, []time.Duration{5 * time.Second, 5 * time.Second}) {
		t.Errorf("sleeps %v", r.sleeps)
	}
}

func TestRunTimeoutDuringWait(t *testing.T) {
	r := newRig(productionTarget())
	r.realSleeps(50 * time.Millisecond)
	r.api.runs = []github.Run{run(1, ".github/workflows/deploy.yml", "push", "in_progress", "")}
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" {
		t.Fatalf("outcome %+v", o)
	}
	wantStates(t, r.log, "pending", "error")
	if reason := lastDesc(t, r.log).Reason; !strings.HasPrefix(reason, "target timeout (50ms)") {
		t.Errorf("reason %q", reason)
	}
	if len(r.sleeps) == 0 || r.sleeps[0] != 10*time.Second {
		t.Errorf("workflow polled every %v, want 10s", r.sleeps)
	}
	if r.jobs.calls() != 0 {
		t.Error("jobs ran after a timeout")
	}
}

func TestRunWaitURLTimeoutKeepsLastAnswer(t *testing.T) {
	tg := productionTarget()
	tg.Steps[0].Wait = &config.Wait{URL: "https://example.dev/ready?sha={sha7}"}
	r := newRig(tg)
	r.realSleeps(50 * time.Millisecond)
	r.site.status["https://example.dev/ready?sha=aaaaaaa"] = 503
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || !strings.Contains(o.Reason, "HTTP 503") || !strings.HasPrefix(o.Reason, "target timeout") {
		t.Fatalf("outcome %+v", o)
	}
	if len(r.sleeps) == 0 || r.sleeps[0] != 5*time.Second {
		t.Errorf("url polled every %v, want 5s", r.sleeps)
	}
}

func TestRunWaitRunRetriesWithOneNamePerStep(t *testing.T) {
	tg := productionTarget()
	tg.Steps[0].Wait = &config.Wait{Run: "curl -fsS $E2E_BASE_URL"}
	r := newRig(tg)
	r.jobs.script = func(name string, n int) runner.JobResult {
		return runner.JobResult{Name: fmt.Sprintf("%s-%d", name, n), OK: n >= 2}
	}
	o := Run(context.Background(), r.in)
	if o.Exit != 0 {
		t.Fatalf("outcome %+v", o)
	}
	if !slices.Equal(r.jobs.scripts, []string{"wait-1", "wait-1"}) || !slices.Equal(r.sleeps, []time.Duration{5 * time.Second}) {
		t.Errorf("scripts %v sleeps %v", r.jobs.scripts, r.sleeps)
	}
}

// A polled script shows only the attempt that ends the step, not each failed try.
func TestRunPolledScriptsShowOnlyTheLastAttempt(t *testing.T) {
	for _, kind := range []string{"wait", "match"} {
		t.Run(kind, func(t *testing.T) {
			tg := productionTarget()
			if kind == "wait" {
				tg.Steps[0].Wait = &config.Wait{Run: "./ready.sh"}
			} else {
				tg.Steps[2].Match = &config.Match{Run: "./check.sh"}
			}
			r := newRig(tg)
			r.jobs.script = func(name string, n int) runner.JobResult {
				return runner.JobResult{Name: name, OK: n >= 5, Reason: "exit 1", Exit: exitCode(1)}
			}
			if o := Run(context.Background(), r.in); o.Exit != 0 {
				t.Fatalf("outcome %+v", o)
			}
			if len(r.jobs.shown) != 1 {
				t.Errorf("shown %v after 5 tries, want one", r.jobs.shown)
			}
		})
	}
}

func TestRunPolledScriptShowsTheFailureThatEndsTheStep(t *testing.T) {
	tg := productionTarget()
	tg.Steps[0].Wait = &config.Wait{Run: "./ready.sh"}
	r := newRig(tg)
	r.realSleeps(50 * time.Millisecond)
	r.jobs.script = func(name string, n int) runner.JobResult {
		return runner.JobResult{Name: name, Reason: "exit 1", Exit: exitCode(1)}
	}
	if o := Run(context.Background(), r.in); o.Exit != 2 {
		t.Fatalf("outcome %+v", o)
	}
	if len(r.jobs.shown) != 1 {
		t.Errorf("shown %v, want the last failed try once", r.jobs.shown)
	}
}

func TestRunMatchEndsAtEntryWithoutStaleRunAttempt(t *testing.T) {
	tg := productionTarget()
	tg.Steps[2].Match.Run = "./check.sh"
	r := newRig(tg)
	r.realSleeps(50 * time.Millisecond)
	r.jobs.script = func(name string, n int) runner.JobResult {
		if n == 1 {
			// The first poll's run fails, and then the hosted page stops naming this commit's entry asset.
			r.site.pages["https://example.dev/"] = `<script src="/assets/index-zz99.js"></script>`
		}
		return runner.JobResult{Name: name, Reason: "exit 1", Exit: exitCode(1)}
	}
	if o := Run(context.Background(), r.in); o.Exit != 2 {
		t.Fatalf("outcome %+v", o)
	}
	if len(r.jobs.scripts) != 1 {
		t.Errorf("scripts %v, want one run attempt", r.jobs.scripts)
	}
	if len(r.jobs.shown) != 0 {
		t.Errorf("shown %v, want no run attempt: the step ended at entry", r.jobs.shown)
	}
}

func TestRunHeadMovedAtRecheck(t *testing.T) {
	r := newRig(previewTarget())
	r.api.head = shaB
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" {
		t.Fatalf("outcome %+v", o)
	}
	wantStates(t, r.log, "pending", "error")
	if !strings.Contains(o.Reason, "moved") {
		t.Errorf("reason %q", o.Reason)
	}
}

// A fetch that fails at the recheck (a stalled remote stopped at its bound, say) is not a moved ref.
func TestRunRecheckFetchFailureIsNotAMovedRef(t *testing.T) {
	r := newRig(productionTarget())
	r.git.fetchErr = errors.New("git fetch: stopped: no answer from origin within 2m0s")
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" {
		t.Fatalf("outcome %+v", o)
	}
	if desc := lastDesc(t, r.log).Reason; strings.Contains(desc, "moved") || !strings.Contains(desc, "could not re-read the ref") {
		t.Errorf("status reason %q", desc)
	}
	if !strings.Contains(o.Reason, "no answer from origin") {
		t.Errorf("reason %q", o.Reason)
	}
}

func TestRunRecheckAlsoGuardsAFailure(t *testing.T) {
	r := newRig(productionTarget())
	r.jobs.failing["e2e-hosted"] = true
	r.git.refs["origin/main"] = shaB
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" {
		t.Fatalf("outcome %+v", o)
	}
}

func TestRunSchedulerRefusal(t *testing.T) {
	cases := map[string]func([]string) (*runner.Result, error){
		"busy error": func([]string) (*runner.Result, error) {
			return nil, fmt.Errorf("admission: %w", &load.BusyError{Waited: time.Minute})
		},
		"resource failure in a job": func(names []string) (*runner.Result, error) {
			return &runner.Result{Jobs: []runner.JobResult{{Name: names[0], Fatal: &load.ResourceError{Job: names[0]}}}}, nil
		},
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(previewTarget())
			r.jobs.result = result
			o := Run(context.Background(), r.in)
			if o.Exit != 3 || o.State != "error" {
				t.Fatalf("outcome %+v", o)
			}
			wantStates(t, r.log, "pending", "error")
			if st := lastDesc(t, r.log); st.Reason != "machine busy" {
				t.Errorf("reason %q", st.Reason)
			}
			if !strings.Contains(r.out.String(), "see the runbook") {
				t.Error("hint not printed")
			}
		})
	}
}

// Design §4.8.5: the queue limit ended a jobs step after one of its jobs had failed. That is the failure of the job
// that failed (exit 1), not machine busy, and the job that never started is not named.
func TestRunQueueLimitAfterAFailedJobIsAFailure(t *testing.T) {
	tg := productionTarget()
	tg.Steps[3].Jobs = []string{"e2e-hosted", "smoke"}
	r := newRig(tg)
	r.jobs.result = func(names []string) (*runner.Result, error) {
		if !slices.Contains(names, "smoke") {
			return &runner.Result{OK: true, Jobs: []runner.JobResult{{Name: names[0], OK: true}}}, nil
		}
		return &runner.Result{Jobs: []runner.JobResult{
			{Name: "e2e-hosted", Reason: "exit code 1", Exit: exitCode(1)},
			{Name: "smoke", NotStarted: true, NotTested: true, Reason: "machine busy"},
		}}, fmt.Errorf("1 job(s) failed; smoke never started: %w", runner.ErrQueueAfterFailure)
	}
	o := Run(context.Background(), r.in)
	if o.Exit != 1 || o.State != "failure" || !slices.Equal(o.Failed, []string{"e2e-hosted"}) {
		t.Fatalf("outcome %+v", o)
	}
}

// A job that a queue limit after a failure cancelled is no failure of its own: when the only failure is one idem
// could not run, the step is still "could not run", with that job's reason.
func TestRunCancelledJobKeepsCouldNotRun(t *testing.T) {
	tg := productionTarget()
	tg.Steps[3].Jobs = []string{"e2e-hosted", "smoke"}
	r := newRig(tg)
	r.jobs.result = func(names []string) (*runner.Result, error) {
		if !slices.Contains(names, "smoke") {
			return &runner.Result{OK: true, Jobs: []runner.JobResult{{Name: names[0], OK: true}}}, nil
		}
		return &runner.Result{Jobs: []runner.JobResult{
			{Name: "e2e-hosted", Reason: "docker run failed (exit 125)", NotTested: true},
			{Name: "smoke", Reason: "run stopped: queue limit", Cancelled: true},
		}}, fmt.Errorf("1 job(s) failed; other never started: %w", runner.ErrQueueAfterFailure)
	}
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" || !strings.Contains(lastDesc(t, r.log).Reason, "e2e-hosted could not run") ||
		!strings.Contains(o.Reason, "docker run failed (exit 125)") {
		t.Fatalf("outcome %+v, status reason %q", o, lastDesc(t, r.log).Reason)
	}
}

func TestRunScriptRefusal(t *testing.T) {
	tg := productionTarget()
	tg.Steps[3] = config.TargetStep{Kind: config.KindRun, Run: "./e2e.sh"}
	r := newRig(tg)
	r.jobs.script = func(name string, _ int) runner.JobResult {
		return runner.JobResult{Name: name, Fatal: &load.BusyError{}}
	}
	if o := Run(context.Background(), r.in); o.Exit != 3 {
		t.Fatalf("outcome %+v", o)
	}
}

func TestRunJobsErrorWithoutResult(t *testing.T) {
	r := newRig(previewTarget())
	r.jobs.result = func([]string) (*runner.Result, error) { return nil, errors.New("plan: unknown job") }
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" || !strings.Contains(o.Reason, "unknown job") {
		t.Fatalf("outcome %+v", o)
	}
}

func TestRunOverridePostsNothing(t *testing.T) {
	r := newRig(previewTarget())
	r.in.Override, r.in.Post = true, nil
	o := Run(context.Background(), r.in)
	if o.Exit != 0 || o.State != "" {
		t.Fatalf("outcome %+v", o)
	}
	r = newRig(previewTarget())
	r.in.Override = true // a Post is set by mistake: still nothing is posted
	r.jobs.failing["e2e-hosted"] = true
	if o := Run(context.Background(), r.in); o.Exit != 1 || len(r.log.posts) != 0 {
		t.Fatalf("outcome %+v, posts %v", o, r.log.posts)
	}
}

// A second attempt on a sha whose first attempt posted success supersedes it with pending first.
func TestRunSecondAttemptPostsPendingFirst(t *testing.T) {
	r := newRig(previewTarget())
	Run(context.Background(), r.in)
	r.in.Clock = NewClock(time.Hour, nil)
	r.jobs = &fakeJobs{failing: map[string]bool{"e2e-hosted": true}, files: r.jobs.files}
	r.in.Jobs = r.jobs
	Run(context.Background(), r.in)
	wantStates(t, r.log, "pending", "success", "pending", "failure")
}

func TestRunPendingPostFailureAborts(t *testing.T) {
	r := newRig(previewTarget())
	r.log.fail["pending"] = errors.New("403 forbidden")
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "" || !strings.Contains(o.Reason, "403") {
		t.Fatalf("outcome %+v", o)
	}
	if len(r.log.posts) != 0 || r.jobs.calls() != 0 || len(r.site.gets) != 0 || len(o.Steps) != 0 {
		t.Errorf("ran on: posts %v, jobs %d, gets %v", r.log.posts, r.jobs.calls(), r.site.gets)
	}
	if !strings.Contains(r.out.String(), "see the runbook") {
		t.Error("hint not printed")
	}
}

// A final post that fails leaves idem/<target> pending, and the attempt exits 2 whatever its steps gave (design
// §4.9), so a trigger retries. The reason keeps the steps' result.
func TestRunFinalPostFailure(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*rig)
		state string
		exit  int
		says  []string
	}{
		{"success post", func(*rig) {}, "success", 2,
			[]string{"all steps passed", "success status could not be posted", "502"}},
		{"failure post", func(r *rig) { r.jobs.failing["e2e-hosted"] = true }, "failure", 2,
			[]string{"e2e-hosted failed", "failure status could not be posted", "502"}},
		{"error post", func(r *rig) { r.jobs.failing["build"] = true }, "error", 2,
			[]string{"build failed", "502"}},
		{"busy error post", func(r *rig) {
			r.jobs.result = func([]string) (*runner.Result, error) { return nil, &load.BusyError{} }
		}, "error", 2, []string{"machine busy", "error status could not be posted", "502"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(previewTarget())
			c.setup(r)
			r.log.fail[c.state] = errors.New("502 bad gateway " + strings.Repeat("x", 500))
			o := Run(context.Background(), r.in)
			if o.Exit != c.exit || o.State != "pending" {
				t.Fatalf("outcome %+v", o)
			}
			for _, s := range c.says {
				if !strings.Contains(o.Reason, s) {
					t.Errorf("reason %q lacks %q", o.Reason, s)
				}
			}
			if strings.Count(o.Reason, "x") > 300 {
				t.Errorf("the post error is not bounded: %d characters", len(o.Reason))
			}
			if !strings.Contains(r.out.String(), "see the runbook") {
				t.Error("hint not printed")
			}
		})
	}
}

// A final post refused because a newer attempt on the commit posted pending since posts nothing and exits 2,
// whatever the steps gave (design §4.9): the newer attempt's result stands.
func TestRunSupersededFinalPost(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(*rig)
		state string
	}{
		{"success", func(*rig) {}, "success"},
		{"failure", func(r *rig) { r.jobs.failing["e2e-hosted"] = true }, "failure"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(previewTarget())
			c.setup(r)
			r.log.fail[c.state] = fmt.Errorf("idem/preview: %w", ErrSuperseded)
			o := Run(context.Background(), r.in)
			if o.Exit != 2 || o.State != "pending" {
				t.Fatalf("outcome %+v", o)
			}
			if !strings.Contains(o.Reason, "superseded by a newer attempt on this commit") ||
				strings.Contains(o.Reason, "could not be posted") {
				t.Errorf("reason %q", o.Reason)
			}
			if !slices.Equal(r.log.states(), []string{"pending"}) {
				t.Errorf("posts %v", r.log.posts)
			}
		})
	}
}

func TestRunWaitStepsNeverCallJobs(t *testing.T) {
	tg := previewTarget()
	tg.Steps = []config.TargetStep{
		{Kind: config.KindWait, Wait: &config.Wait{Workflow: "ci.yml"}},
		{Kind: config.KindWait, Wait: previewComment()},
		{Kind: config.KindWait, Wait: &config.Wait{URL: "https://pr-{pr}.example.dev/"}},
		{Kind: config.KindMatch, Match: &config.Match{Health: &config.Health{Path: "/api/health", Field: "sha"}}},
	}
	r := newRig(tg)
	o := Run(context.Background(), r.in)
	if o.Exit != 0 {
		t.Fatalf("outcome %+v\n%s", o, r.out)
	}
	if n := r.jobs.calls(); n != 0 {
		t.Errorf("wait steps called Jobs %d times", n)
	}
}

func TestRunCommentTextIsExpanded(t *testing.T) {
	r := newRig(previewTarget())
	r.realSleeps(50 * time.Millisecond)
	r.api.comments = []github.Comment{by(bot, "Preview (commit {sha7})")}
	if o := Run(context.Background(), r.in); o.Exit != 2 {
		t.Fatalf("a comment with the raw placeholder matched: %+v", o)
	}
}

// A health check with expect: a site that is up and names this commit but is not ok is no match, and the status says
// why in a few words. A non-2xx answer is no match either, whatever its body.
func TestRunHealthExpect(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		code       int
		exit       int
		reason     string
	}{
		{"ok", `{"ok":true,"sha":"aaaaaaa"}`, 0, 0, ""},
		{"not ok", `{"ok":false,"sha":"aaaaaaa"}`, 0, 2, `health field "ok" is false, want true; target timeout`},
		{"no ok", `{"sha":"aaaaaaa"}`, 0, 2, `health response has no "ok" field; target timeout`},
		{"not JSON", `up`, 0, 2, `health response is not JSON; target timeout`},
		{"503 with ok", `{"ok":true,"sha":"aaaaaaa"}`, 503, 2, `hosted /api/health answered HTTP 503; target timeout`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := previewTarget()
			tg.Steps[3].Match = &config.Match{Health: &config.Health{Path: "/api/health", Field: "sha", Expect: map[string]any{"ok": true}}}
			r := newRig(tg)
			r.realSleeps(50 * time.Millisecond)
			r.site.pages["https://pr-7.example.dev/api/health"] = tc.body
			if tc.code != 0 {
				r.site.status["https://pr-7.example.dev/api/health"] = tc.code
			}
			o := Run(context.Background(), r.in)
			if o.Exit != tc.exit {
				t.Fatalf("outcome %+v", o)
			}
			if tc.exit == 0 {
				return
			}
			if reason := lastDesc(t, r.log).Reason; !strings.HasPrefix(reason, tc.reason) {
				t.Errorf("status reason %q, want it to start %q", reason, tc.reason)
			}
		})
	}
}

// A hostile health body (bidi override, C1 CSI) reaches neither the posted status nor the console raw.
func TestRunHostileHealthBodyStaysEscaped(t *testing.T) {
	for _, body := range []string{
		`{"ok":{"m":"` + hostile + `"},"sha":"aaaaaaa"}`,
		`{"ok":"` + hostile + `","sha":"aaaaaaa"}`,
		`{"ok":true,"sha":"` + rlo + `aaaaaa` + csi + `"}`,
	} {
		tg := previewTarget()
		tg.Steps[3].Match = &config.Match{Health: &config.Health{Path: "/api/health", Field: "sha", Expect: map[string]any{"ok": true}}}
		r := newRig(tg)
		r.realSleeps(50 * time.Millisecond)
		r.site.pages["https://pr-7.example.dev/api/health"] = body
		o := Run(context.Background(), r.in)
		if o.Exit != 2 {
			t.Fatalf("outcome %+v", o)
		}
		for where, s := range map[string]string{"status": strings.Join(r.log.posts, "\n"), "console": r.out.String(), "reason": o.Reason} {
			if hasHostile(s) {
				t.Errorf("body %s: the %s carries a hostile rune: %q", body, where, s)
			}
		}
	}
}

// A comment with the text by someone other than the step's author never releases the wait: the target times out,
// not tested, and runs no job. The status reason carries no login; the person is told whose comment was skipped.
func TestRunForgedCommentDoesNotReleaseTheWait(t *testing.T) {
	r := newRig(previewTarget())
	r.realSleeps(50 * time.Millisecond)
	r.api.comments = []github.Comment{by("mallory", "Preview (commit aaaaaaa) is ready")}
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" {
		t.Fatalf("outcome %+v", o)
	}
	if r.jobs.calls() != 0 {
		t.Error("jobs ran after a forged comment")
	}
	reason := lastDesc(t, r.log).Reason
	if !strings.HasPrefix(reason, "target timeout (50ms)") || strings.Contains(reason, "mallory") {
		t.Errorf("status reason %q", reason)
	}
	if !strings.Contains(o.Reason, `is by "mallory", not "deploy-bot[bot]"`) {
		t.Errorf("reason %q does not say whose comment was skipped", o.Reason)
	}
}

func TestRunBadPlaceholderPostsNothing(t *testing.T) {
	tg := productionTarget()
	tg.Steps[0].Wait = &config.Wait{URL: "https://example.dev/{nope}"}
	r := newRig(tg)
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || len(r.log.posts) != 0 || !strings.Contains(o.Reason, "{nope}") {
		t.Fatalf("outcome %+v, posts %v", o, r.log.posts)
	}
}

func TestRunNeverPostsAnEmptyReason(t *testing.T) {
	tg := productionTarget()
	tg.Steps[1] = config.TargetStep{Kind: config.KindRun, Run: "./prepare.sh"}
	r := newRig(tg)
	r.jobs.script = func(name string, _ int) runner.JobResult { return runner.JobResult{Name: name} }
	o := Run(context.Background(), r.in)
	if o.Exit != 2 {
		t.Fatalf("outcome %+v", o)
	}
	if st := lastDesc(t, r.log); strings.TrimSpace(st.Reason) == "" {
		t.Errorf("empty reason in %q", r.log.posts)
	}
	if reasonOr("  ") != "no reason given" {
		t.Error("reasonOr")
	}
}

func TestRunClockPausesDuringJobs(t *testing.T) {
	r := newRig(productionTarget())
	r.in.Clock = NewClock(200*time.Millisecond, nil)
	r.jobs.result = func(names []string) (*runner.Result, error) {
		resume := r.in.Clock.Pause() // a queue wait longer than the whole timeout
		time.Sleep(300 * time.Millisecond)
		resume()
		return &runner.Result{OK: true, Jobs: []runner.JobResult{{Name: names[0], OK: true}}}, nil
	}
	if o := Run(context.Background(), r.in); o.Exit != 0 {
		t.Fatalf("a paused wait counted against the target timeout: %+v", o)
	}
}

// A job a queue limit kept waiting never ran, so it gives no reason for the failure: the detail names why the job idem
// could not run failed, also when the waiting job comes first.
func TestRunNotStartedJobDoesNotGiveTheReason(t *testing.T) {
	tg := productionTarget()
	tg.Steps[3].Jobs = []string{"smoke", "e2e-hosted"}
	r := newRig(tg)
	r.jobs.result = func(names []string) (*runner.Result, error) {
		if !slices.Contains(names, "smoke") {
			return &runner.Result{OK: true, Jobs: []runner.JobResult{{Name: names[0], OK: true}}}, nil
		}
		return &runner.Result{Jobs: []runner.JobResult{
			{Name: "smoke", NotStarted: true, NotTested: true, Reason: "1 job(s) failed; smoke never started: machine busy"},
			{Name: "e2e-hosted", Reason: "docker run failed (exit 125)", NotTested: true},
		}}, fmt.Errorf("1 job(s) failed; smoke never started: %w", runner.ErrQueueAfterFailure)
	}
	o := Run(context.Background(), r.in)
	if o.Exit != 2 || o.State != "error" || !strings.Contains(o.Reason, "docker run failed (exit 125)") || strings.Contains(o.Reason, "machine busy") {
		t.Fatalf("outcome %+v", o)
	}
	// Nor is it named among the jobs that could not run.
	if got := lastDesc(t, r.log).Reason; !strings.Contains(got, "e2e-hosted could not run") || strings.Contains(got, "smoke") {
		t.Errorf("status reason %q names the job that never started", got)
	}
}

// A step whose only result is a job that never started says so, with its reason, and never names it as failed. With
// a job that failed by itself, that job is named, not the one that never started.
func TestRunOnlyNotStartedJobsDidNotStart(t *testing.T) {
	cases := []struct {
		name string
		jobs []runner.JobResult
		want string
	}{
		{"only not started", []runner.JobResult{
			{Name: "smoke", NotStarted: true, NotTested: true, Reason: "run stopped: 1 job(s) failed; smoke never started: machine busy"},
		}, "smoke did not start"},
		{"a failed job too", []runner.JobResult{
			{Name: "build", Reason: "exit code 1", Exit: exitCode(1)},
			{Name: "smoke", NotStarted: true, NotTested: true, Reason: "run stopped: 1 job(s) failed; smoke never started: machine busy"},
		}, "build failed"},
	}
	for _, c := range cases {
		tg := productionTarget()
		tg.Steps[3].Jobs = []string{"smoke"}
		r := newRig(tg)
		r.jobs.result = func(names []string) (*runner.Result, error) {
			if !slices.Contains(names, "smoke") {
				return &runner.Result{OK: true, Jobs: []runner.JobResult{{Name: names[0], OK: true}}}, nil
			}
			return &runner.Result{Jobs: c.jobs}, fmt.Errorf("1 job(s) failed; smoke never started: %w", runner.ErrQueueAfterFailure)
		}
		o := Run(context.Background(), r.in)
		got := lastDesc(t, r.log).Reason
		if o.Exit != 2 || o.State != "error" || !strings.Contains(got, c.want) || (c.want == "build failed" && strings.Contains(got, "smoke")) {
			t.Errorf("%s: outcome %+v, status reason %q, want %q", c.name, o, got, c.want)
		}
	}
}

// couldNotRun and firstReason leave out a job that never started and one that was cancelled, wherever it comes.
func TestCouldNotRunLeavesOutStoppedJobs(t *testing.T) {
	res := &runner.Result{Jobs: []runner.JobResult{
		{Name: "smoke", NotStarted: true, NotTested: true, Reason: "run stopped: queue limit"},
		{Name: "lint", Cancelled: true, Reason: "run stopped: queue limit"},
		{Name: "build", OK: true},
		{Name: "e2e-hosted", NotTested: true, Reason: "docker run failed (exit 125)"},
	}}
	if got := couldNotRun(res); !slices.Equal(got, []string{"e2e-hosted"}) {
		t.Errorf("couldNotRun = %v", got)
	}
	if got := firstReason(res); got != "docker run failed (exit 125)" {
		t.Errorf("firstReason = %q", got)
	}
	// A job that failed by itself still means nil: the step failed, it was not that idem could not run it.
	res.Jobs = append(res.Jobs, runner.JobResult{Name: "unit", Reason: "exit code 1", Exit: exitCode(1)})
	if got := couldNotRun(res); got != nil {
		t.Errorf("couldNotRun = %v, want nil", got)
	}
}

// hungOff is a job the hang rule stopped with the network off: a failure of its own (sched.Judge).
func hungOff(name string) runner.JobResult {
	return runner.JobResult{Name: name, Mode: "enforce", Hung: true,
		Reason: "hung: no output, CPU or disk use for 3m0s; if it waits on purpose, raise or turn off `hang:` in .idem.yml"}
}

// hungOn is a job or run step the hang rule stopped with the network on: not tested, stop no-progress.
func hungOn(name string) runner.JobResult {
	return runner.JobResult{Name: name, Mode: "enforce", Net: true, Hung: true, StoppedBy: runner.StopNoProgress,
		Stop: runner.StopNoProgress, Limit: 3 * time.Minute, Reason: "no output, CPU or disk use for 3m0s with the network on, not tested"}
}

// Design §4.8.6, §4.9: a hang in a target. With the network off, a job a jobs step named that hangs after the gate
// point is a failure naming it; before the gate point, or pulled in through needs, it says nothing about the site:
// error, exit 2. With the network on, a hang is never a failure: error, "not tested: no progress", exit 3, before the
// gate point or after it, for a job or a run step. A job that failed by itself beside it after the gate point is still
// a failure naming only that job. Each attempt posts pending and its final status, nothing else.
func TestRunHungJobs(t *testing.T) {
	smokeFailed := runner.JobResult{Name: "smoke", Mode: "enforce", Reason: "exit code 1", Exit: exitCode(1)}
	slow := runner.JobResult{Name: "smoke", Mode: "enforce", Reason: "timed out after 8m0s, not tested: ran 8m0s with 5.9 of 12.0 cores",
		StoppedBy: runner.StopTimeout, Stop: runner.StopTimeout, Ran: 8 * time.Minute, Limit: 8 * time.Minute}
	// step answers the jobs step that names e2e-hosted (after the gate point) with jobs; others pass.
	step := func(jobs ...runner.JobResult) func(*rig) {
		return func(r *rig) {
			r.in.Target.Steps[4].Jobs = []string{"e2e-hosted", "smoke"}
			r.jobs.result = func(names []string) (*runner.Result, error) {
				if !slices.Contains(names, "e2e-hosted") {
					return &runner.Result{OK: true}, nil
				}
				return &runner.Result{Jobs: jobs}, nil
			}
		}
	}
	build := func(j runner.JobResult) func(*rig) {
		return func(r *rig) {
			r.jobs.result = func([]string) (*runner.Result, error) { return &runner.Result{Jobs: []runner.JobResult{j}}, nil }
		}
	}
	runStep := func(at int) func(*rig) {
		return func(r *rig) {
			r.in.Target.Steps = slices.Insert(r.in.Target.Steps, at, config.TargetStep{Kind: config.KindRun, Run: "./smoke.sh"})
			r.jobs.script = func(name string, _ int) runner.JobResult { return hungOn(name) }
		}
	}
	for _, c := range []struct {
		name   string
		setup  func(*rig)
		exit   int
		state  string
		failed []string // failure
		reason string   // error: the status reason
		says   []string // in the reason for the person
	}{
		{"network off, named, after the gate", step(hungOff("e2e-hosted")), 1, "failure", []string{"e2e-hosted"}, "", nil},
		{"network off, before the gate", build(hungOff("build")), 2, "error", nil, "build failed", nil},
		{"network off, pulled in after the gate", step(hungOff("build"), runner.JobResult{Name: "e2e-hosted", Skipped: true, Reason: "needs build"}),
			2, "error", nil, "build failed", nil},
		{"network on, named, after the gate", step(hungOn("e2e-hosted")), 3, "error", nil, "no progress",
			[]string{"not tested: e2e-hosted made no progress for 3m0s with the network on"}},
		{"network on, before the gate", build(hungOn("build")), 3, "error", nil, "no progress",
			[]string{"build made no progress for 3m0s with the network on"}},
		{"network on, run step after the gate", runStep(5), 3, "error", nil, "no progress",
			[]string{"run-6 made no progress for 3m0s with the network on"}},
		{"network on, run step before the gate", runStep(0), 3, "error", nil, "no progress",
			[]string{"run-1 made no progress for 3m0s with the network on"}},
		{"network on, beside a job that failed", step(hungOn("e2e-hosted"), smokeFailed), 1, "failure", []string{"smoke"}, "", nil},
		{"network on, beside a network-off hang", step(hungOn("e2e-hosted"), hungOff("smoke")), 1, "failure", []string{"smoke"}, "", nil},
		// Both are not tested; the timeout outranks no progress, as in the run's metrics stop (SlowError.Stop).
		{"network on, beside a timeout", step(hungOn("e2e-hosted"), slow), 3, "error", nil, "too slow on this machine",
			[]string{"too slow on this machine: smoke reached its 8m0s timeout", "e2e-hosted made no progress for 3m0s"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(previewTarget())
			c.setup(r)
			o := Run(context.Background(), r.in)
			if o.Exit != c.exit || o.State != c.state || !slices.Equal(o.Failed, c.failed) {
				t.Fatalf("outcome %+v", o)
			}
			wantStates(t, r.log, "pending", c.state)
			st := lastDesc(t, r.log)
			switch c.state {
			case "failure":
				if !slices.Equal(st.Failed, c.failed) {
					t.Errorf("status names %v, want %v", st.Failed, c.failed)
				}
			case "error":
				if st.Reason != c.reason {
					t.Errorf("status reason %q, want %q", st.Reason, c.reason)
				}
			}
			for _, s := range c.says {
				if !strings.Contains(o.Reason, s) {
					t.Errorf("reason %q lacks %q", o.Reason, s)
				}
			}
			if c.reason == "no progress" && strings.Contains(o.Reason, "too slow") {
				t.Errorf("a hang is not slowness: %q", o.Reason)
			}
		})
	}
}

// Design §4.9: with the scheduler on, a memory kill (a resource failure, §4.8.6) is error "not tested: machine busy",
// exit 3, before the gate point or after it, for a job or a run step: in observe the container has no memory limit, so
// a kill means the Docker VM ran out. Observe does not retry it, so the job's own result carries it. A job that failed
// by itself beside it is still the failure, and the killed job is never named. Off is as before: a failure. Enforce is
// unchanged: its second kill is the job's Fatal, and the refusal names the kills.
func TestRunMemoryKillIsMachineBusy(t *testing.T) {
	oom := func(name, mode string) runner.JobResult {
		return runner.JobResult{Name: name, Mode: mode, Resource: true, Reason: "killed: out of memory (limit 0 B)"}
	}
	fatal := func(name string) runner.JobResult {
		j := oom(name, "enforce")
		j.Fatal = &load.ResourceError{Job: name, Attempts: 2, Exhausted: "memory"}
		return j
	}
	smokeFailed := runner.JobResult{Name: "smoke", Mode: "observe", Reason: "exit code 1", Exit: exitCode(1)}
	step := func(jobs ...runner.JobResult) func(*rig) {
		return func(r *rig) {
			r.in.Target.Steps[4].Jobs = []string{"e2e-hosted", "smoke"}
			r.jobs.result = func(names []string) (*runner.Result, error) {
				if !slices.Contains(names, "e2e-hosted") {
					return &runner.Result{OK: true}, nil
				}
				return &runner.Result{Jobs: jobs}, nil
			}
		}
	}
	build := func(jobs ...runner.JobResult) func(*rig) {
		return func(r *rig) {
			r.jobs.result = func([]string) (*runner.Result, error) { return &runner.Result{Jobs: jobs}, nil }
		}
	}
	runStep := func(j func(name string) runner.JobResult) func(*rig) {
		return func(r *rig) {
			r.in.Target.Steps = append(r.in.Target.Steps, config.TargetStep{Kind: config.KindRun, Run: "./smoke.sh"})
			r.jobs.script = func(name string, _ int) runner.JobResult { return j(name) }
		}
	}
	const killed = "out of memory"
	const refused = "was killed for memory 2 times"
	for _, c := range []struct {
		name   string
		setup  func(*rig)
		exit   int
		state  string
		failed []string // failure
		reason string   // error: the status reason
		says   string   // error: in the reason for the person
	}{
		{"observe, named, after the gate", step(oom("e2e-hosted", "observe")), 3, "error", nil, "machine busy", killed},
		{"observe, before the gate", build(oom("build", "observe")), 3, "error", nil, "machine busy", killed},
		{"observe, run step after the gate", runStep(func(n string) runner.JobResult { return oom(n, "observe") }), 3, "error", nil, "machine busy", killed},
		{"observe, beside a job that failed", step(oom("e2e-hosted", "observe"), smokeFailed), 1, "failure", []string{"smoke"}, "", ""},
		{"observe, beside a job that failed, before the gate", build(oom("install", "observe"), smokeFailed), 2, "error", nil, "smoke failed", ""},
		{"off, named, after the gate", step(oom("e2e-hosted", "off")), 1, "failure", []string{"e2e-hosted"}, "", ""},
		{"enforce, named, after the gate", step(fatal("e2e-hosted")), 3, "error", nil, "machine busy", refused},
		{"enforce, run step after the gate", runStep(fatal), 3, "error", nil, "machine busy", refused},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(previewTarget())
			c.setup(r)
			o := Run(context.Background(), r.in)
			if o.Exit != c.exit || o.State != c.state || !slices.Equal(o.Failed, c.failed) {
				t.Fatalf("outcome %+v", o)
			}
			wantStates(t, r.log, "pending", c.state)
			st := lastDesc(t, r.log)
			switch c.state {
			case "failure":
				if !slices.Equal(st.Failed, c.failed) {
					t.Errorf("status names %v, want %v", st.Failed, c.failed)
				}
			case "error":
				if st.Reason != c.reason || !strings.Contains(o.Reason, c.says) {
					t.Errorf("status reason %q, want %q; person's %q, want it to say %q", st.Reason, c.reason, o.Reason, c.says)
				}
			}
		})
	}
}

// A polled check that times out after a last attempt the hang rule or its own timeout stopped says what that attempt
// was stopped by, once: the attempt's own "not tested" is left out, since the target says it.
func TestRunPolledAttemptReasonSaysNotTestedOnce(t *testing.T) {
	timedOut := func(name string) runner.JobResult {
		return runner.JobResult{Name: name, Mode: "enforce", Net: true, StoppedBy: runner.StopTimeout, Stop: runner.StopTimeout,
			Reason: "timed out after 5m0s, not tested: ran 5m0s with 0.1 of 12.0 cores"}
	}
	for _, c := range []struct {
		name    string
		kind    config.StepKind
		attempt func(string) runner.JobResult
		want    string
	}{
		{"wait, hung", config.KindWait, hungOn,
			"target timeout (50ms), last try no output, CPU or disk use for 3m0s with the network on"},
		{"wait, timed out", config.KindWait, timedOut, "target timeout (50ms), last try timed out after 5m0s"},
		{"match, hung", config.KindMatch, hungOn,
			"match run: no output, CPU or disk use for 3m0s with the network on; target timeout (50ms)"},
		{"match, timed out", config.KindMatch, timedOut, "match run: timed out after 5m0s; target timeout (50ms)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tg := previewTarget()
			if c.kind == config.KindWait {
				tg.Steps[1] = config.TargetStep{Kind: config.KindWait, Wait: &config.Wait{Run: "./ready.sh"}}
			} else {
				tg.Steps[3] = config.TargetStep{Kind: config.KindMatch, Match: &config.Match{Run: "./same.sh"}}
			}
			r := newRig(tg)
			r.realSleeps(50 * time.Millisecond)
			r.jobs.script = func(name string, _ int) runner.JobResult { return c.attempt(name) }
			o := Run(context.Background(), r.in)
			if o.Exit != 2 || o.State != "error" || o.Reason != c.want {
				t.Fatalf("outcome %+v, want the reason %q", o, c.want)
			}
		})
	}
}

// laneTarget waits for a workflow, matches /api/health, then runs e2e: a target whose jobs come after the gate point
// and that needs no workspace file, so a native session can serve it.
func laneTarget(timeout time.Duration) *rig {
	tg := &config.Target{Name: "production", On: "push", URL: "https://example.dev", Timeout: timeout,
		Steps: []config.TargetStep{
			{Kind: config.KindWait, Wait: &config.Wait{Workflow: "deploy.yml"}},
			{Kind: config.KindMatch, Match: &config.Match{Health: &config.Health{Path: "/api/health"}}},
			{Kind: config.KindJobs, Jobs: []string{"e2e"}},
		}}
	r := newRig(tg)
	r.site.pages["https://example.dev/api/health"] = `{"sha":"aaaaaaa"}`
	return r
}

// targetSession opens a real session whose jobs run on the host, as the app opens one for a target: no run clock
// (RunLimit -1), and the target's clock paused around each wait.
func targetSession(t *testing.T, yaml string, mon *load.Monitor, clock *Clock) *runner.Session {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	s, err := runner.Open(context.Background(), runner.Options{
		Repo: &git.Repo{Dir: t.TempDir()}, Config: cfg, Sha: shaA, Tree: tree, Mode: plan.Full, Native: true, Parallel: 2,
		View: &ui.Plain{W: io.Discard}, RunID: "R", LockDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"),
		Monitor: mon, Alive: func(lock.Holder) bool { return true }, RunLimit: -1, Pause: clock.Pause,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// laneMonitor is a scheduler in mode with room for four default jobs on the host and fast polls, waiting at most
// queue for the machine.
func laneMonitor(t *testing.T, mode userconfig.Mode, queue time.Duration) *load.Monitor {
	t.Helper()
	mem := int64(5<<30) + 1<<20 // over four 1 GiB asks at the 85% ceiling
	take := func(context.Context) (sched.Sample, error) {
		return sched.Sample{HostCap: sched.Pool{CPU: 12, Mem: mem}, VMCap: sched.Pool{CPU: 12, Mem: mem}, MemPressure: 2}, nil
	}
	dir := t.TempDir()
	mon := &load.Monitor{Mode: mode, Store: sched.Store{Dir: dir + "/sched", Sample: take, Spacing: time.Millisecond,
		PollMin: 5 * time.Millisecond, PollMax: 20 * time.Millisecond, Heartbeat: 20 * time.Millisecond},
		MetricsDir: dir + "/metrics", Repo: "r", Sha: shaA, RunID: "R", Poll: 10 * time.Millisecond, Take: take, Queue: queue,
		Ceiling: 0.85, Now: time.Now}
	t.Cleanup(func() { mon.Finish(load.RunEnd{}) })
	return mon
}

// holdHeavyLane makes another repo's e2e hold the heavy lane until the test ends.
func holdHeavyLane(t *testing.T, mon *load.Monitor) {
	t.Helper()
	h, err := mon.Store.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef", Job: "e2e"},
		sched.OnHost, sched.Heavy, 1<<30, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Release) // before the temp dir goes: the heartbeat writes until Release returns
}

// Design §4.8.5, §4.9: in enforce a heavy target job waits in the heavy lane, off the target's clock, and limits.queue
// bounds the wait: then the target ends as the scheduler's refusal, error "not tested: machine busy", exit 3. A light
// job beside the same holder, and a heavy one in observe, never wait.
func TestRunHeavyTargetJobWaitsInTheLane(t *testing.T) {
	const heavy = "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {e2e: {heavy: true, steps: [{run: 'true'}]}}\n"
	const light = "version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs: {e2e: {heavy: false, steps: [{run: 'true'}]}}\n"
	t.Run("enforce, heavy", func(t *testing.T) {
		const queue = 500 * time.Millisecond
		mon := laneMonitor(t, userconfig.Enforce, queue)
		holdHeavyLane(t, mon)
		// The target's own timeout is shorter than the wait: the wait must be off its clock.
		r := laneTarget(200 * time.Millisecond)
		r.in.Jobs = targetSession(t, heavy, mon, r.in.Clock)
		start := time.Now()
		o := Run(context.Background(), r.in)
		took := time.Since(start)
		if o.Exit != 3 || o.State != "error" {
			t.Fatalf("outcome %+v", o)
		}
		wantStates(t, r.log, "pending", "error")
		if st := lastDesc(t, r.log); st.Reason != "machine busy" {
			t.Errorf("status reason %q", st.Reason)
		}
		if !strings.Contains(o.Reason, "heavy lane behind gamma e2e") || took < queue {
			t.Errorf("after %s: reason %q, want a wait of limits.queue (%s) for the heavy lane", took, o.Reason, queue)
		}
	})
	for _, c := range []struct {
		name, yaml string
		mode       userconfig.Mode
	}{
		{"enforce, light", light, userconfig.Enforce},
		{"observe, heavy", heavy, userconfig.Observe},
	} {
		t.Run(c.name, func(t *testing.T) {
			mon := laneMonitor(t, c.mode, 5*time.Second)
			holdHeavyLane(t, mon)
			r := laneTarget(time.Hour)
			r.in.Jobs = targetSession(t, c.yaml, mon, r.in.Clock)
			if o := Run(context.Background(), r.in); o.Exit != 0 || o.State != "success" {
				t.Fatalf("outcome %+v", o)
			}
		})
	}
}

// Design §4.8.5, §4.9: limits.run does not apply to a target. A job that runs past it passes; the target's own timeout
// is what bounds it.
func TestRunTargetHasNoRunLimit(t *testing.T) {
	const yaml = "version: 1\nimage: {ref: ghcr.io/o/r-ci}\nlimits: {run: 50ms}\njobs: {e2e: {steps: [{run: 'sleep 0.4'}]}}\n"
	for name, mode := range map[string]userconfig.Mode{"off": userconfig.Off, "observe": userconfig.Observe, "enforce": userconfig.Enforce} {
		t.Run(name, func(t *testing.T) {
			r := laneTarget(time.Hour)
			r.in.Jobs = targetSession(t, yaml, laneMonitor(t, mode, 5*time.Second), r.in.Clock)
			if o := Run(context.Background(), r.in); o.Exit != 0 || o.State != "success" {
				t.Fatalf("a job past limits.run (50ms) in a target: outcome %+v", o)
			}
		})
	}
	t.Run("the target's timeout", func(t *testing.T) {
		r := laneTarget(150 * time.Millisecond)
		r.in.Jobs = targetSession(t, strings.Replace(yaml, "sleep 0.4", "sleep 5", 1), laneMonitor(t, userconfig.Observe, 5*time.Second), r.in.Clock)
		start := time.Now()
		o := Run(context.Background(), r.in)
		if o.Exit != 2 || o.State != "error" || lastDesc(t, r.log).Reason != "target timeout (150ms)" || time.Since(start) > 3*time.Second {
			t.Fatalf("outcome %+v after %s", o, time.Since(start))
		}
	})
}

// A polled check (a wait or match run line) whose attempt hangs with the network on is not ready yet, as one that
// exits non-zero or reaches its timeout: the step tries again, and the hang alone never ends it.
func TestRunPolledScriptThatHangsIsRetried(t *testing.T) {
	tg := productionTarget()
	tg.Steps[0] = config.TargetStep{Kind: config.KindWait, Wait: &config.Wait{Run: "./ready.sh"}}
	r := newRig(tg)
	r.jobs.script = func(name string, n int) runner.JobResult {
		if n == 1 {
			return hungOn(name)
		}
		return runner.JobResult{Name: name, OK: true}
	}
	o := Run(context.Background(), r.in)
	if o.Exit != 0 || o.State != "success" || len(r.jobs.scripts) != 2 {
		t.Fatalf("outcome %+v after %d tries", o, len(r.jobs.scripts))
	}
}

// Design §4.9, §7.1: a target's job or run step its own timeout stopped is not tested: error, "not tested: too slow
// on this machine", exit 3, never failure, before the gate point or after it. A job that failed by itself beside it
// after the gate is still a failure, listing only that job.
func TestRunTimeoutStopIsNotTested(t *testing.T) {
	slow := runner.JobResult{Name: "e2e-hosted", Reason: "timed out after 8m0s, not tested: ran 8m0s with 5.9 of 12.0 cores",
		Stop: runner.StopTimeout, Ran: 8 * time.Minute, Usage: load.Usage{CPU: 5.9, Cores: 12, Samples: 90}}
	for _, c := range []struct {
		name   string
		setup  func(*rig)
		exit   int
		state  string
		failed []string
	}{
		{"named job after the gate", func(r *rig) {
			r.jobs.result = func(names []string) (*runner.Result, error) {
				if !slices.Equal(names, []string{"e2e-hosted"}) {
					return &runner.Result{OK: true}, nil
				}
				return &runner.Result{Jobs: []runner.JobResult{slow}}, nil
			}
		}, 3, "error", nil},
		{"build before the gate", func(r *rig) {
			r.jobs.result = func(names []string) (*runner.Result, error) {
				b := slow
				b.Name = "build"
				return &runner.Result{Jobs: []runner.JobResult{b}}, nil
			}
		}, 3, "error", nil},
		{"beside a job that failed", func(r *rig) {
			r.in.Target.Steps[4].Jobs = []string{"e2e-hosted", "smoke"}
			r.jobs.result = func(names []string) (*runner.Result, error) {
				if !slices.Contains(names, "e2e-hosted") {
					return &runner.Result{OK: true}, nil
				}
				return &runner.Result{Jobs: []runner.JobResult{slow, {Name: "smoke", Reason: "exit code 1", Exit: exitCode(1)}}}, nil
			}
		}, 1, "failure", []string{"smoke"}},
		{"run step after the gate", func(r *rig) {
			r.in.Target.Steps = append(r.in.Target.Steps, config.TargetStep{Kind: config.KindRun, Run: "./smoke.sh"})
			r.jobs.script = func(name string, _ int) runner.JobResult {
				s := slow
				s.Name = name
				return s
			}
		}, 3, "error", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(previewTarget())
			c.setup(r)
			o := Run(context.Background(), r.in)
			if o.Exit != c.exit || o.State != c.state || !slices.Equal(o.Failed, c.failed) {
				t.Fatalf("outcome %+v", o)
			}
			if c.state == "error" {
				if st := lastDesc(t, r.log); st.Reason != "too slow on this machine" {
					t.Errorf("status reason %q", st.Reason)
				}
				if !strings.Contains(o.Reason, "not tested: too slow on this machine: ") || !strings.Contains(o.Reason, "ran 8m0s with 5.9 of 12.0 cores") {
					t.Errorf("reason %q", o.Reason)
				}
			}
		})
	}
}
