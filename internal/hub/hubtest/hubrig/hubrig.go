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
	h := &Hub{Dir: dir, Sock: paths.Socket(dir), Clock: clk, GitHub: &hubtest.GitHub{Clock: clk}}
	var w core.Worker = o.Worker
	if w == nil {
		h.Worker = hubtest.NewWorker()
		w = h.Worker
	}
	h.Engine = core.New(core.Options{
		Store: hubtest.NewMemStore(), Worker: w, Poster: h.GitHub, Clock: clk, Settings: policy.Settings{Cap: 6},
	})
	if err := h.Engine.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o.Resolver == nil {
		o.Resolver = accept.Git{}
	}
	if o.Version == "" {
		o.Version = "0.5.0"
	}
	h.srv = server.New(server.Options{
		Engine: h.Engine, Resolver: o.Resolver, Validator: o.Validator, Accepter: accept.New(), Version: o.Version,
		Binary: "/opt/homebrew/bin/idem", PID: 77, Checks: o.Checks, Poll: 2 * time.Millisecond,
		PageURL: o.PageURL, PageToken: o.PageToken,
	})
	if h.ln, err = net.Listen("unix", h.Sock); err != nil {
		t.Fatal(err)
	}
	go h.srv.Serve(h.ln)
	t.Cleanup(h.Stop)
	return h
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
