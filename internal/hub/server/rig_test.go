package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
)

var epoch = time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// spyEngine is the real engine plus a record of the calls the server forwards without a visible effect.
type spyEngine struct {
	*core.Engine
	mu      sync.Mutex
	nudged  []string
	deleted [][2]string
}

func (s *spyEngine) Nudge(sha string) error {
	s.mu.Lock()
	s.nudged = append(s.nudged, sha)
	s.mu.Unlock()
	return s.Engine.Nudge(sha)
}

func (s *spyEngine) BranchDeleted(common, ref string) error {
	s.mu.Lock()
	s.deleted = append(s.deleted, [2]string{common, ref})
	s.mu.Unlock()
	return s.Engine.BranchDeleted(common, ref)
}

// fakeResolver answers for repo alpha. A sha made of "c" is refused, one made of "d" fails inside the hub.
type fakeResolver struct{}

func (fakeResolver) Resolve(_ context.Context, req api.SubmitRequest) (api.Run, error) {
	switch req.Sha[0] {
	case 'c':
		return api.Run{}, api.Refuse("commit %s is not in this repository", req.Sha)
	case 'd':
		return api.Run{}, errors.New("git exploded")
	}
	return api.Run{
		Repo: api.RepoRef{CommonDir: "/w/alpha/.git", MainDir: "/w/alpha", Name: "alpha",
			GitHub: []api.GitHubRemote{{Remote: "origin", Owner: "acme", Name: "alpha"}}},
		Sha: req.Sha, Tree: "tree-" + req.Sha[:4], Ref: req.Ref, Remotes: req.Remotes, Class: req.Class,
		DefaultBranch: req.DefaultBranch,
	}, nil
}

func (fakeResolver) CommonDir(_ context.Context, path string) (string, error) {
	if path != "/w/alpha" {
		return "", api.Refuse("%s is not a git checkout", path)
	}
	return "/w/alpha/.git", nil
}

type fakeAccepter struct {
	mu   sync.Mutex
	got  []api.Run
	fail error
}

func (a *fakeAccepter) Accept(r api.Run) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.got = append(a.got, r)
	return a.fail
}

type fakeValidator struct{ err error }

func (v fakeValidator) Validate(context.Context, api.Run) error { return v.err }

type rig struct {
	t       *testing.T
	eng     *spyEngine
	srv     *Server
	acc     *fakeAccepter
	val     *fakeValidator
	sp      *hubtest.Spawner
	clock   *hubtest.Clock
	worker  *hubtest.Worker
	handler http.Handler
}

func newRig(t *testing.T) *rig { t.Helper(); return newRigWithHealth(t, nil) }

// newRigWithHealth is newRig with an engine that reads health; nil: no pause at all.
func newRigWithHealth(t *testing.T, health core.HealthSource) *rig {
	t.Helper()
	clk := hubtest.NewClock(epoch)
	r := &rig{t: t, acc: &fakeAccepter{}, sp: &hubtest.Spawner{}, clock: clk, worker: hubtest.NewWorker()}
	r.val = &fakeValidator{}
	r.eng = &spyEngine{Engine: core.New(core.Options{
		Store: hubtest.NewMemStore(), Worker: r.worker, Poster: &hubtest.GitHub{Clock: clk}, Clock: clk,
		Settings: policy.Settings{Cap: 6}, Spawn: r.sp.Spawn, Health: health,
	})}
	if err := r.eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.srv = New(Options{
		Engine: r.eng, Resolver: fakeResolver{}, Validator: r.val, Accepter: r.acc,
		Version: "0.5.0", Binary: "/opt/homebrew/bin/idem", PID: 4242, Poll: 2 * time.Millisecond,
		Checks: func() []api.Check { return []api.Check{{Name: "docker", OK: true}} },
	})
	r.handler = r.srv.Handler()
	return r
}

// call sends one request through the handler without a socket.
func (r *rig) call(method, path string, body any) *httptest.ResponseRecorder {
	r.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			r.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("bad json %q: %v", rec.Body.String(), err)
	}
	return v
}

func (r *rig) submit(sha, branch string) api.SubmitResponse {
	r.t.Helper()
	rec := r.call("POST", "/v1/runs", api.SubmitRequest{
		RepoPath: "/w/alpha", Sha: sha, Ref: "refs/heads/" + branch, Remotes: []string{"origin"},
	})
	if rec.Code != http.StatusOK {
		r.t.Fatalf("submit: %d %s", rec.Code, rec.Body)
	}
	return decode[api.SubmitResponse](r.t, rec)
}

// finish runs every queued worker task and delivers the posts.
func (r *rig) finish() {
	r.t.Helper()
	r.sp.RunAll()
	for i := 0; i < 20; i++ {
		if _, err := r.eng.Flush(context.Background()); err != nil {
			r.t.Fatal(err)
		}
		r.clock.Advance(time.Minute)
	}
}

func mustContain(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("%q does not contain %q", s, p)
		}
	}
}
