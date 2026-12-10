// Package hubrig starts a real hub server on a unix socket inside a test, with a scripted worker and a fake GitHub.
// The hook, the commands and doctor are tested against it. It is a separate package because hubtest is imported by
// the server's own tests, and the server cannot be imported back from there. Production code never imports it.
package hubrig

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/accept"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/hub/policy"
	"github.com/koficodedat/idem/internal/hub/server"
)

// Options say what the hub is made of. The zero value is a hub of version 0.5.0 that passes every run.
type Options struct {
	Version   string             // default 0.5.0
	Resolver  server.Resolver    // default accept.Git{}: the repo must have run `idem hub add`
	Validator server.Validator   // default none
	Worker    core.Worker        // default a scripted hubtest.Worker that passes
	Checks    func() []api.Check // the hello self-checks; default none
	// PageURL and PageToken are what hello says about the run page (no page is served): the origin, and whether it
	// asks for a token. Default: no page.
	PageURL   string
	PageToken bool
	// Fair gives the hub a heavy lane that orders runs and heavy leases (policy: fair). Default: no lane, so a heavy
	// lease is granted at once.
	Fair bool
	// Logf gets the server's lease lines.
	Logf func(format string, args ...any)
	// Health is the engine's health source. The test makes the engine read it with Hub.Engine.CheckHealth. Nil: the
	// hub never pauses.
	Health core.HealthSource
}

// Hub is a running test hub.
type Hub struct {
	Dir    string // the state directory; point IDEM_STATE_DIR at it
	Sock   string
	Engine *core.Engine
	Worker *hubtest.Worker // set when the default worker is used
	GitHub *hubtest.GitHub
	Clock  *hubtest.Clock

	srv *server.Server
	ln  net.Listener
	o   Options
	w   core.Worker
}

// Start runs a hub until the test ends. The state directory is short, because a unix socket path may hold only about
// 100 bytes.
func Start(t testing.TB, o Options) *Hub {
	t.Helper()
	dir, err := os.MkdirTemp("", "ihr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	clk := hubtest.NewClock(time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC))
	h := &Hub{Dir: dir, Sock: paths.Socket(dir), Clock: clk, GitHub: &hubtest.GitHub{Clock: clk}, o: o}
	h.w = o.Worker
	if h.w == nil {
		h.Worker = hubtest.NewWorker()
		h.w = h.Worker
	}
	if h.o.Resolver == nil {
		h.o.Resolver = accept.Git{}
	}
	if h.o.Version == "" {
		h.o.Version = "0.5.0"
	}
	h.boot(t)
	t.Cleanup(h.Stop)
	return h
}

// boot builds the engine and the server and listens on the socket.
func (h *Hub) boot(t testing.TB) {
	t.Helper()
	o := h.o
	h.Engine = core.New(core.Options{
		Store: hubtest.NewMemStore(), Worker: h.w, Poster: h.GitHub, Clock: h.Clock, Settings: policy.Settings{Cap: 6, Fair: o.Fair},
		Health: o.Health,
	})
	if err := h.Engine.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.srv = server.New(server.Options{
		Engine: h.Engine, Resolver: o.Resolver, Validator: o.Validator, Accepter: accept.New(), Version: o.Version,
		Binary: "/opt/homebrew/bin/idem", PID: 77, Checks: o.Checks, Poll: 2 * time.Millisecond,
		PageURL: o.PageURL, PageToken: o.PageToken, Logf: o.Logf,
	})
	ln, err := net.Listen("unix", h.Sock)
	if err != nil {
		t.Fatal(err)
	}
	h.ln = ln
	go h.srv.Serve(ln)
}

// Restart stops the hub the way a crash does (every connection closed at once) and starts a new one on the same
// socket. Its engine is new: leases are gone, runs are gone.
func (h *Hub) Restart(t testing.TB) {
	t.Helper()
	h.Stop()
	h.boot(t)
}

// Stop shuts the hub's server down at once, in-flight streams included, and removes the socket file. A test that
// wants the stale file of a killed hub makes one itself.
func (h *Hub) Stop() {
	_ = h.srv.Shutdown(0)
	_ = h.ln.Close()
	_ = os.Remove(h.Sock)
}

// Runs is every run the hub holds, oldest first.
func (h *Hub) Runs() []api.Run { return h.Engine.Runs() }
