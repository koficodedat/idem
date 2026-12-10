package client

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
	"github.com/koficodedat/idem/internal/hub/server"
)

var epoch = time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

// sockPath is a short socket path: a unix socket path may hold only about 100 bytes.
func sockPath(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "ic")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return filepath.Join(d, "hub.sock")
}

// serve answers on a unix socket with h until the test ends.
func serve(t *testing.T, sock string, h http.Handler) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: h}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
}

// fast are options with short timeouts so failure paths take milliseconds.
func fast(sock string) Options {
	return Options{Socket: sock, HelloTimeout: 150 * time.Millisecond, Version: "0.5.0"}
}

type fakeResolver struct{}

func (fakeResolver) Resolve(_ context.Context, req api.SubmitRequest) (api.Run, error) {
	if req.Sha[0] == 'c' {
		return api.Run{}, api.Refuse("commit %s is not in this repository", req.Sha)
	}
	return api.Run{
		Repo: api.RepoRef{CommonDir: "/w/alpha/.git", MainDir: "/w/alpha", Name: "alpha"},
		Sha:  req.Sha, Tree: "tree", Ref: req.Ref, Class: req.Class, DefaultBranch: req.DefaultBranch,
	}, nil
}

func (fakeResolver) CommonDir(context.Context, string) (string, error) { return "/w/alpha/.git", nil }

// hub is a real server over a real socket with a fake worker, and the pieces a test steers it with.
type hub struct {
	sock string
	eng  *core.Engine
	sp   *hubtest.Spawner
	clk  *hubtest.Clock
	mu   sync.Mutex
}

func startHub(t *testing.T, version string) *hub {
	t.Helper()
	clk := hubtest.NewClock(epoch)
	h := &hub{sock: sockPath(t), sp: &hubtest.Spawner{}, clk: clk}
	h.eng = core.New(core.Options{
		Store: hubtest.NewMemStore(), Worker: hubtest.NewWorker(), Poster: &hubtest.GitHub{Clock: clk}, Clock: clk,
		Settings: policy.Settings{Cap: 6}, Spawn: h.sp.Spawn,
	})
	if err := h.eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Engine: h.eng, Resolver: fakeResolver{}, Version: version, Binary: "/opt/homebrew/bin/idem", PID: 77, Poll: 2 * time.Millisecond})
	serve(t, h.sock, srv.Handler())
	return h
}

func (h *hub) finishRuns(t *testing.T) {
	t.Helper()
	h.sp.RunAll()
	for i := 0; i < 20; i++ {
		if _, err := h.eng.Flush(context.Background()); err != nil {
			t.Error(err) // not Fatal: tests call this from a goroutine
			return
		}
		h.clk.Advance(time.Minute)
	}
}

func as[T error](t *testing.T, err error) T {
	t.Helper()
	var target T
	if !errors.As(err, &target) {
		t.Fatalf("want %T, got %v", target, err)
	}
	return target
}
