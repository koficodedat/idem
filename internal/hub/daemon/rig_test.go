package daemon

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/config"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/selfupdate"
	"github.com/koficodedat/idem/internal/hub/server"
)

const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type fakeResolver struct{}

func (fakeResolver) Resolve(_ context.Context, req api.SubmitRequest) (api.Run, error) {
	return api.Run{
		Repo: api.RepoRef{CommonDir: "/w/alpha/.git", MainDir: "/w/alpha", Name: "alpha",
			GitHub: []api.GitHubRemote{{Remote: "origin", Owner: "acme", Name: "alpha"}}},
		Sha: req.Sha, Tree: "tree-" + req.Sha[:4], Ref: req.Ref, Remotes: []string{"origin"},
	}, nil
}

func (fakeResolver) CommonDir(context.Context, string) (string, error) { return "/w/alpha/.git", nil }

// fakePins records what the daemon asks of the pin keeper.
type fakePins struct {
	mu         sync.Mutex
	accepted   []string
	sweeps     int
	reconciled int
	// slowFor makes Sweep and Reconcile take that long, calling tick every 20 ms like a long git sweep does.
	slowFor time.Duration
}

func (f *fakePins) slow(tick func()) {
	end := time.Now().Add(f.slowFor)
	for time.Now().Before(end) {
		time.Sleep(20 * time.Millisecond)
		if tick != nil {
			tick()
		}
	}
}

func (f *fakePins) Accept(r api.Run) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accepted = append(f.accepted, r.ID)
	return nil
}

func (f *fakePins) Sweep(_ []api.Run, tick func()) []error {
	f.mu.Lock()
	f.sweeps++
	first := f.sweeps == 1
	f.mu.Unlock()
	if first { // the first sweep is the long one
		f.slow(tick)
	}
	return nil
}

func (f *fakePins) Reconcile(_ []api.Run, tick func()) error {
	f.mu.Lock()
	f.reconciled++
	f.mu.Unlock()
	f.slow(tick)
	return nil
}

func (f *fakePins) counts() (accepted, sweeps, reconciled int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.accepted), f.sweeps, f.reconciled
}

// syncBuf is a log buffer that tests can read while the hub writes.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// hub is one daemon on a scratch directory with fakes for the worker, the poster and git.
type hub struct {
	t      *testing.T
	dir    string
	o      Options
	worker *hubtest.Worker
	gh     *hubtest.GitHub
	pins   *fakePins
	log    *syncBuf
	cancel context.CancelFunc
	done   chan result
}

type result struct {
	code int
	err  error
}

func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "idh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func newHub(t *testing.T) *hub {
	t.Helper()
	h := &hub{t: t, dir: shortDir(t), worker: hubtest.NewWorker(), pins: &fakePins{}, log: &syncBuf{}, gh: &hubtest.GitHub{}}
	cfg := config.Defaults()
	cfg.Page = false // a test that wants the run page turns it on with a port of its own
	h.o = Options{
		StateDir: h.dir, Config: cfg, Worker: h.worker, Poster: h.gh,
		Resolver: fakeResolver{}, Pins: h.pins, Version: "0.5.0", Binary: "/opt/homebrew/bin/idem",
		Log: h.log, Exit: func(int) {}, TermDrain: 2 * time.Second, DrainPoll: 5 * time.Millisecond,
		Pulse: 10 * time.Millisecond, Watchdog: time.Minute,
	}
	return h
}

// start runs the daemon in the background and waits until it answers.
func (h *hub) start() context.Context {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan result, 1)
	go func() {
		code, err := Run(ctx, h.o)
		h.done <- result{code, err}
	}()
	h.t.Cleanup(func() { cancel(); h.wait(10 * time.Second) })
	h.waitUp()
	return ctx
}

func (h *hub) opts() client.Options {
	return client.Options{Socket: filepath.Join(h.dir, server.SocketName), HelloTimeout: time.Second, Version: "0.5.0"}
}

func (h *hub) waitUp() {
	h.t.Helper()
	for i := 0; i < 500; i++ {
		if _, _, err := client.Connect(context.Background(), h.opts()); err == nil {
			return
		}
		select {
		case r := <-h.done:
			h.t.Fatalf("the hub exited at start: %+v\nlog:\n%s", r, h.log)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("the hub never answered\nlog:\n%s", h.log)
}

func (h *hub) client() *client.Client {
	h.t.Helper()
	c, _, err := client.Connect(context.Background(), h.opts())
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

// wait returns the daemon's result, or fails after d.
func (h *hub) wait(d time.Duration) result {
	h.t.Helper()
	select {
	case r := <-h.done:
		h.done <- r // keep it for a second reader
		return r
	case <-time.After(d):
		h.t.Fatalf("the hub did not stop within %v\nlog:\n%s", d, h.log)
	}
	return result{}
}

func (h *hub) submit(sha, branch string) api.Run {
	h.t.Helper()
	resp, err := h.client().Submit(context.Background(), api.SubmitRequest{RepoPath: "/w/alpha", Sha: sha, Ref: "refs/heads/" + branch})
	if err != nil {
		h.t.Fatal(err)
	}
	return resp.Run
}

func (h *hub) runState(id string) api.Run {
	h.t.Helper()
	r, err := h.client().Get(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

// leaveStaleSocket makes the socket file a crashed hub leaves behind: it exists and nobody listens.
func (h *hub) leaveStaleSocket(path string) {
	h.t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		h.t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 1000; i++ {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// changing is a binary stat that reports a new binary after n calls.
func changing(n int) func() (selfupdate.Stamp, error) {
	var mu sync.Mutex
	calls := 0
	return func() (selfupdate.Stamp, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		p := "/Cellar/idem/0.5.0/bin/idem"
		if calls > n {
			p = "/Cellar/idem/0.5.1/bin/idem"
		}
		return selfupdate.Stamp{Path: p, Size: 1}, nil
	}
}
