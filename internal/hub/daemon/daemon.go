// Package daemon is `idem hub run`: it joins the store, the engine, the socket server, the watchdog and the
// self-update watcher into one process (plan 2.1, 7.2 and 8). The parts do the work; this package only starts them in
// order and stops them in order.
//
// Start: take the instance lock, open the store, start the engine (it repairs what a crash cut short), release the
// pins of runs that ended, listen on the socket. Stop, on SIGTERM or a replaced binary: refuse new runs, start no
// more, let the working runs finish up to a limit, then stop everything and exit 0. Whatever is still waiting stays on
// disk for the next hub.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/config"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/selfupdate"
	"github.com/koficodedat/idem/internal/hub/server"
	"github.com/koficodedat/idem/internal/hub/store"
	"github.com/koficodedat/idem/internal/hub/watchdog"
)

// PinKeeper keeps the pin refs of runs (internal/hub/accept.Pins).
type PinKeeper interface {
	server.Accepter
	// Sweep releases the pins of runs whose outcome is decided, a bounded number per call. It calls tick as it works.
	Sweep(runs []api.Run, tick func()) []error
	// Reconcile runs once at start: it removes pins that belong to no waiting or working run, counts every finished
	// run as released, and pins again a run that is still waiting. It calls tick as it works.
	Reconcile(runs []api.Run, tick func()) error
}

// Options are everything a hub is made of. The zero value of a timing field means its default.
type Options struct {
	StateDir string
	Config   config.Config
	// MetricsDir is the scheduler's metrics log (STATE/metrics, shared with sync runs). The hub reads it for the
	// expected wait and appends one line for each run it decides. Empty: no waits shown, no lines written.
	MetricsDir string
	// HeavyLane is the user config's heavy-lane (how many heavy jobs the machine runs at once; 0 is 1). The hub's own
	// order for the heavy lane follows it, in every scheduler mode.
	HeavyLane int

	// The parts that touch the world. TODO(worker): the real Worker and Poster come from internal/hub/worker and
	// internal/hub/gh; the hub run command passes them in (internal/cli/hubparts.go).
	Worker    core.Worker
	Poster    core.Poster
	Resolver  server.Resolver
	Validator server.Validator // nil: no deep checks yet
	Pins      PinKeeper

	// Recover clears what a hub that died left behind (containers, volumes, leases of its dead pid). It runs once, at
	// start, before the engine dispatches anything, and returns how many objects it removed. A failure is logged, never
	// fatal. Nil: nothing to recover. RecoverLimit bounds it (default 30 s): a Docker that does not answer must not
	// trip the watchdog.
	Recover      func(ctx context.Context) (int, error)
	RecoverLimit time.Duration
	// SelfCheck is the worker's check of the environment the hub runs in (hello's checks). It gets the git common dirs of
	// the repositories the hub serves. Its answer is kept for SelfCheckEvery (default 30 s): every client command says
	// hello, and the checks run Docker and gh. Checks, below, are added to it.
	SelfCheck      func(ctx context.Context, gitDirs []string) []api.Check
	SelfCheckEvery time.Duration
	// Health builds the engine's health source (internal/hub/worker.Probe), given the git dirs of the repositories the hub
	// serves. The engine reads it every HealthEvery (default 10 s) and starts no runs while Docker does not answer or the
	// disk is under Config.MinFreeGiB (core/health.go). Nil: the hub never pauses.
	Health      func(gitDirs func() []string) core.HealthSource
	HealthEvery time.Duration
	// Close releases the parts when the hub has stopped (the poster's reruns). Nil: nothing.
	Close func()

	Version string
	Binary  string // the path hello reports
	Checks  func() []api.Check

	Clock core.Clock // default: the system clock
	Log   io.Writer  // default: stderr
	// PeerCheck decides who may connect. Default: only this process's own uid.
	PeerCheck server.PeerCheck
	// Exit ends the process when the watchdog trips. Default: os.Exit.
	Exit func(int)

	TermDrain       time.Duration // how long a SIGTERM waits for working runs; default 15 s (launchd gives 20)
	UpdateDrain     time.Duration // how long a replaced binary waits for working runs; default 30 min
	DrainPoll       time.Duration // default 250 ms
	UnwindWait      time.Duration // how long a stop waits for the runs it cut off to remove their containers; default 4 s
	Pulse           time.Duration // the loop that stamps progress; default 5 s
	Watchdog        time.Duration // no progress for this long trips the watchdog; default 60 s
	WatchdogEvery   time.Duration // default 5 s
	SelfUpdateEvery time.Duration // default 30 s
	// KeepFor is how long a finished run is kept. Default: Config.KeepDays days. Tests set a short one.
	KeepFor time.Duration
	// PruneEvery is how often finished runs older than KeepFor are forgotten; default 24 h.
	PruneEvery time.Duration
	// BinaryStat stamps the hub's own executable. Nil turns self-update off.
	BinaryStat func() (selfupdate.Stamp, error)
	// OnPulse runs at the start of each pulse. Tests use it to wedge the loop.
	OnPulse func()
}

func def(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}

// keepFor is the retention window.
func (o Options) keepFor() time.Duration {
	if o.KeepFor > 0 {
		return o.KeepFor
	}
	days := o.Config.KeepDays
	if days <= 0 {
		days = config.DefaultKeepDays
	}
	return time.Duration(days) * 24 * time.Hour
}

func (o Options) withDefaults() Options {
	o.PruneEvery = def(o.PruneEvery, 24*time.Hour)
	o.TermDrain = def(o.TermDrain, 15*time.Second)
	o.UpdateDrain = def(o.UpdateDrain, 30*time.Minute)
	o.DrainPoll = def(o.DrainPoll, 250*time.Millisecond)
	o.UnwindWait = def(o.UnwindWait, 4*time.Second)
	o.Pulse = def(o.Pulse, 5*time.Second)
	o.Watchdog = def(o.Watchdog, watchdog.DefaultTimeout)
	o.WatchdogEvery = def(o.WatchdogEvery, watchdog.DefaultEvery)
	o.SelfUpdateEvery = def(o.SelfUpdateEvery, selfupdate.DefaultEvery)
	if o.Clock == nil {
		o.Clock = core.Real{}
	}
	if o.Log == nil {
		o.Log = os.Stderr
	}
	if o.Exit == nil {
		o.Exit = os.Exit
	}
	if o.PeerCheck == nil {
		o.PeerCheck = server.RequireUID(uint32(os.Getuid()), server.PeerUID)
	}
	return o
}

// Run is the hub. It returns when the hub is told to stop, and the exit code to use. A hub that finds another one
// running returns (0, *store.HeldError): the caller prints "already running (pid N)" and exits 0.
func Run(ctx context.Context, o Options) (int, error) {
	o = o.withDefaults()
	st, err := store.Open(o.StateDir)
	if err != nil {
		return 1, fmt.Errorf("open state directory: %w", err)
	}
	lock, err := store.AcquireLock(o.StateDir)
	if err != nil {
		if _, held := err.(*store.HeldError); held {
			return 0, err
		}
		return 1, fmt.Errorf("take the instance lock: %w", err)
	}
	defer lock.Release()
	h := &proc{o: o, logger: log.New(o.Log, "", log.LstdFlags)}
	return h.run(ctx, st, lock)
}

// proc is one running hub process.
type proc struct {
	o      Options
	logger *log.Logger
	eng    *core.Engine
	srv    *server.Server
	dog    *watchdog.Dog

	mu      sync.Mutex
	lastErr map[string]string // what each reporter last logged, so a repeating failure is logged once
}

func (h *proc) logf(format string, args ...any) { h.logger.Printf(format, args...) }

// logChange logs msg for a reporter only when it differs from the last one it logged, and says when it clears.
func (h *proc) logChange(who, msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastErr == nil {
		h.lastErr = map[string]string{}
	}
	if h.lastErr[who] == msg {
		return
	}
	h.lastErr[who] = msg
	if msg != "" {
		h.logf("%s: %s", who, msg)
	}
}

func (h *proc) run(ctx context.Context, st *store.Store, lock *store.Lock) (int, error) {
	o := h.o
	engCtx, stopAll := context.WithCancel(context.Background())
	defer stopAll()
	pg := h.listenPage() // before the engine: it needs to know whether statuses may link to the page
	var health core.HealthSource
	if o.Health != nil {
		health = o.Health(h.servedDirs) // h.eng is set before the first reading
	}
	h.eng = core.New(core.Options{
		Store: st, Worker: o.Worker, Poster: o.Poster, Clock: o.Clock, Settings: o.settings(),
		History: o.history(o.Clock.Now), OnEnded: o.onEnded(), PageURL: pg.pageURL(),
		OnError: func(err error) { h.logChange("engine", err.Error()) },
		Health:  health, MinFree: o.Config.MinFree(), HealthEvery: o.HealthEvery, OnPause: h.logPause,
	})
	h.startWatchdog(engCtx) // before the slow start work, which stamps as it goes
	h.recover(engCtx)
	defer pg.stop()
	if err := h.eng.Start(engCtx); err != nil {
		return 1, fmt.Errorf("start engine: %w", err)
	}
	h.dog.Stamp()
	// Pins match the runs on disk: stale pins go, finished runs count as released, and a run a crash left without
	// its pin gets one. A failure only means a commit stays pinned a little longer or a run is pinned late.
	if err := o.Pins.Reconcile(h.eng.Runs(), h.dog.Stamp); err != nil {
		h.logf("pins: %v", err)
	}
	h.dog.Stamp()
	ln, err := server.Listen(o.StateDir, lock)
	if err != nil {
		return 1, err
	}
	h.srv = server.New(server.Options{
		Engine: h.eng, Resolver: o.Resolver, Validator: o.Validator, Accepter: o.Pins,
		Version: o.Version, Binary: o.Binary, PID: os.Getpid(), Checks: h.checks(engCtx),
		PageURL: pg.origin(), PageToken: pg.hasToken(), Logf: h.logf,
	})
	h.logf("idem hub %s started (pid %d, state %s)", o.Version, os.Getpid(), o.StateDir)
	h.servePage(pg)

	var serving sync.WaitGroup
	serving.Add(2)
	go func() { defer serving.Done(); _ = h.srv.Serve(server.WithPeerCheck(ln, o.PeerCheck)) }()
	go func() { defer serving.Done(); _ = h.eng.Serve(engCtx) }()
	go h.pulse(engCtx)
	go h.retire(engCtx)
	go h.eng.WatchHealth(engCtx)
	update := h.startSelfUpdate(engCtx)

	select {
	case <-ctx.Done():
		h.drain(ctx, "stop requested", o.TermDrain)
	case <-update:
		h.drain(ctx, "binary changed", o.UpdateDrain)
	}
	stopAll()
	h.unwind()
	if err := h.srv.Shutdown(shutdownGrace); err != nil {
		h.logf("%s", shutdownNote(err))
	}
	serving.Wait()
	if o.Close != nil {
		o.Close()
	}
	h.logf("idem hub stopped")
	return 0, nil
}

// shutdownGrace is how long the server waits for requests in flight (an `idem wait` or `idem watch` stream follows a
// run until it ends) once the drain is over. It has nothing to do with the drain limit.
const shutdownGrace = 2 * time.Second

// shutdownNote words a failed server shutdown. A bare "context deadline exceeded" read as the drain running out; it
// is only clients that were still connected after shutdownGrace, and the server closed them.
func shutdownNote(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("shutdown: clients still connected after %v were disconnected (the drain was over)", shutdownGrace)
	}
	return fmt.Sprintf("shutdown: %v", err)
}

func (h *proc) startWatchdog(ctx context.Context) {
	h.dog = &watchdog.Dog{
		Timeout: h.o.Watchdog, Every: h.o.WatchdogEvery, Clock: h.o.Clock, Exit: h.o.Exit,
		Dump: func() {
			h.logf("watchdog: no progress in %v; dumping goroutines and exiting", h.o.Watchdog)
			watchdog.DumpGoroutines(h.o.Log)
		},
	}
	h.dog.Stamp()
	go h.dog.Run(ctx)
}

// startSelfUpdate watches the executable. The returned channel receives once when it changes.
func (h *proc) startSelfUpdate(ctx context.Context) <-chan struct{} {
	changed := make(chan struct{}, 1)
	if h.o.BinaryStat == nil {
		return changed
	}
	w := &selfupdate.Watcher{
		Stat: h.o.BinaryStat, Every: h.o.SelfUpdateEvery, Clock: h.o.Clock,
		OnChange: func() { changed <- struct{}{} },
		OnError:  func(err error) { h.logChange("self-update", err.Error()) },
	}
	go w.Run(ctx)
	return changed
}
