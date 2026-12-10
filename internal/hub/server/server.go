// Package server is the hub's HTTP API (plan 2.3): HTTP/1.1 over a unix socket in the state directory. The socket is
// 0600 in a 0700 directory and each connection's peer uid is checked, so only the owner reaches it. Handlers stay
// thin: the engine decides, the Resolver reads the repo, the Validator makes the deep checks, the Accepter pins.
package server

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
)

// Engine is what the server needs from core.Engine.
type Engine interface {
	Submit(in api.Run) (core.SubmitResult, error)
	Runs() []api.Run
	Get(id string) (api.Run, bool)
	Events(id string) ([]api.Event, error)
	Cancel(id string) error
	BranchDeleted(commonDir, ref string) error
	Nudge(sha string) error
	Health() api.Health
	// Place is the run's place in line, 1 for the next; 0 when it is not waiting.
	Place(id string) int
	// Queue is the waiting runs in the order they start, their places and the known expected waits.
	Queue() (queued []api.Run, place map[string]int, wait map[string]time.Duration)
	// AcquireLease registers a host command's lease (core.Engine.AcquireLease), or fails with core.ErrTooManyLeases; the
	// caller closes it.
	AcquireLease(req api.LeaseRequest, repo api.RepoRef) (*core.Lease, error)
	// Leases lists the open leases and who asked since the hub started.
	Leases() api.LeaseList
}

// Resolver reads the repo for a submission (internal/hub/accept.Git). Errors that a person can fix are *api.Refusal.
type Resolver interface {
	// Resolve fills the run's repo, tree and remotes from the repo itself.
	Resolve(ctx context.Context, req api.SubmitRequest) (api.Run, error)
	// CommonDir is the git common dir of the checkout at path.
	CommonDir(ctx context.Context, path string) (string, error)
}

// Validator makes the deep checks that need the repo's contents at the sha: the config parses, the idem version
// meets `idem:`, no submodules (plan 2.5). The hook builder implements it. A *api.Refusal makes the push exit 2; any
// other error is the hub's own failure.
type Validator interface {
	Validate(ctx context.Context, run api.Run) error
}

// Accepter keeps an accepted run safe: it pins the commit and makes the runs directory (internal/hub/accept.Pins).
type Accepter interface {
	Accept(run api.Run) error
}

// Options are the parts a Server is built from.
type Options struct {
	Engine    Engine
	Resolver  Resolver
	Validator Validator // nil: no deep checks
	Accepter  Accepter  // nil: no pins (tests)
	Version   string    // the hub's idem version
	Binary    string    // the hub's executable path
	PID       int
	Checks    func() []api.Check // the self-check slot of hello; nil: none
	Poll      time.Duration      // how often an event stream looks for news; default 250 ms
	// PageURL and PageToken are what hello says about the run page: its origin, empty when it is not bound, and whether
	// it asks for a token.
	PageURL   string
	PageToken bool
	// Logf, when set, gets one line for each lease asked, granted and ended, with the holder's idem version: the log is
	// where "which idem still asks for leases" is read from. Nil: nothing is logged.
	Logf func(format string, args ...any)
}

// Server serves the API. Build it with New.
type Server struct {
	o        Options
	draining atomic.Bool
	http     *http.Server
}

// New builds a server.
func New(o Options) *Server {
	if o.Poll <= 0 {
		o.Poll = 250 * time.Millisecond
	}
	s := &Server{o: o}
	s.http = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	return s
}

// Drain makes the server refuse new runs. Reads, cancels and the event streams of runs that are working go on.
func (s *Server) Drain() { s.draining.Store(true) }

// Serve answers on the listener until Shutdown. It returns http.ErrServerClosed after a clean Shutdown.
func (s *Server) Serve(ln net.Listener) error { return s.http.Serve(ln) }

// Shutdown stops accepting connections and waits up to grace for requests in flight, then closes the rest.
func (s *Server) Shutdown(grace time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	err := s.http.Shutdown(ctx)
	if err != nil {
		_ = s.http.Close()
	}
	return err
}

// Handler is the API without a listener. Tests call it directly.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/hello", s.hello)
	mux.HandleFunc("POST /v1/runs", s.submit)
	mux.HandleFunc("GET /v1/runs", s.list)
	mux.HandleFunc("GET /v1/runs/{id}", s.get)
	mux.HandleFunc("GET /v1/runs/{id}/events", s.events)
	mux.HandleFunc("POST /v1/runs/{id}/cancel", s.cancel)
	mux.HandleFunc("POST /v1/landed", s.landed)
	mux.HandleFunc("POST /v1/branch-deleted", s.branchDeleted)
	mux.HandleFunc("POST /v1/leases", s.openLease)
	mux.HandleFunc("GET /v1/leases", s.listLeases)
	mux.HandleFunc("GET /v1/queue", s.queue)
	mux.HandleFunc("GET /v1/health", s.health)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, api.CodeBadRequest, "no such endpoint: "+r.Method+" "+r.URL.Path)
	})
	return mux
}
