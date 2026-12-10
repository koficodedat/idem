// Package lease is the host command's side of a hub lease (plan 12.1, slice 3): `idem lock` and `idem run --native` ask
// the hub for a lease over its socket and keep the connection open while the command runs. The hub frees the lease when
// the connection closes, so a client that dies leaves nothing behind and no pid has to be checked.
//
// The hub is an addition, never a requirement. Every way it can be unusable (no socket, a stale one, a hub that does not
// answer in 300 ms, another protocol, one too old to know leases) leaves the caller exactly where it was: on the scheduler's
// files, silently. A hub that goes away while a lease is held does not stop the command; the lease is asked for again in
// the background.
package lease

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/version"
)

const (
	// DefaultConnect is how long the first look for the hub may take: connecting and its hello together.
	DefaultConnect = 300 * time.Millisecond
	// defaultAnswer bounds how long a hub that took the connection may take to answer a lease request.
	defaultAnswer = 2 * time.Second
	maxRetry      = 5 * time.Second
)

// Options say where the hub is and who is asking.
type Options struct {
	Client  client.Options
	Connect time.Duration // default DefaultConnect
	// Label names the command for people: "lock" or "run --native". The job's name follows it. Never put the
	// command's arguments here: they may carry secrets, and the hub shows and logs this text.
	Label   string
	Cwd     string // default the working directory
	Version string // default this idem's version
	PID     int    // default this process
	// Note says something to the person, on stderr. Nil: nothing is said.
	Note func(string)
	// Retry is the first pause between tries to get a lease back after the hub went away; it doubles up to 5 s.
	Retry time.Duration
}

// Gate asks one hub for leases.
type Gate struct {
	c *client.Client
	o Options
}

// Open looks for the hub with no kickstart and a short budget. It returns nil, with nothing said, when there is no hub
// to use: the caller then goes on with the scheduler's files as it always did. Hub mode need not be on for the repo.
func Open(ctx context.Context, o Options) *Gate {
	if o.Connect <= 0 {
		o.Connect = DefaultConnect
	}
	co := o.Client
	co.DialTimeout, co.HelloTimeout = o.Connect, o.Connect
	if co.CallTimeout <= 0 {
		co.CallTimeout = defaultAnswer
	}
	ctx, cancel := context.WithTimeout(ctx, o.Connect)
	defer cancel()
	c, _, err := client.Connect(ctx, co)
	if err != nil {
		return nil
	}
	if o.Cwd == "" {
		o.Cwd, _ = os.Getwd()
		if o.Cwd == "" {
			o.Cwd = string(filepath.Separator)
		}
	}
	if o.Version == "" {
		o.Version = version.Version
	}
	if o.PID == 0 {
		o.PID = os.Getpid()
	}
	if o.Retry <= 0 {
		o.Retry = time.Second
	}
	return &Gate{c: c, o: o}
}

func (g *Gate) say(msg string) {
	if g.o.Note != nil {
		g.o.Note(msg)
	}
}

func (g *Gate) request(job string, lane sched.Lane, mem int64) api.LeaseRequest {
	class := api.LeaseLight
	if lane == sched.Heavy {
		class = api.LeaseHeavy
	}
	cmd := job
	if g.o.Label != "" {
		cmd = g.o.Label + " " + job
	}
	return api.LeaseRequest{Command: cmd, Cwd: g.o.Cwd, Class: class, Mem: mem, PID: g.o.PID, Version: g.o.Version}
}

// Lease asks for a lease for job and, for a heavy one, waits for its turn (calling wait with why while it does). It
// returns release, which gives the lease back and is safe to call more than once. A nil release with a nil error means
// the hub could not be used: the caller goes on with the scheduler's files. The only error is ctx's, when the wait was
// cancelled.
//
// The lease is not tied to ctx once it is granted: the command's own interrupt must not free the lease before the command
// has stopped. Only release does.
func (g *Gate) Lease(ctx context.Context, job string, lane sched.Lane, mem int64, wait func(string)) (release func(), err error) {
	req := g.request(job, lane, mem)
	hctx, cancel := context.WithCancel(context.Background())
	s, err := g.c.OpenLease(hctx, req)
	if err != nil {
		cancel()
		return nil, ctx.Err() // the hub cannot give a lease: nil, nil
	}
	stop := context.AfterFunc(ctx, s.Close) // a cancelled wait hangs up, and so leaves the line
	err = untilGranted(s, wait)
	if !stop() || err != nil {
		cancel()
		s.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		g.say("idem: the hub went away while the command waited; using the file queue instead")
		return nil, nil
	}
	h := &holding{g: g, req: req, cancel: cancel, done: make(chan struct{})}
	go h.watch(hctx, s)
	return h.release, nil
}

// untilGranted reads frames until the lease is granted. wait hears each place a queued lease has.
func untilGranted(s *client.LeaseStream, wait func(string)) error {
	for {
		name, l, err := s.Next()
		if err != nil {
			return err
		}
		switch name {
		case api.LeaseGrantedEvent:
			return nil
		case api.LeaseQueuedEvent:
			if wait != nil {
				wait(queuedText(l))
			}
		}
	}
}

func queuedText(l api.Lease) string {
	if l.Place > 0 {
		return "waiting for its turn on the hub's heavy lane (place " + strconv.Itoa(l.Place) + ")"
	}
	return "waiting for its turn on the hub's heavy lane"
}

// holding is a granted lease and the goroutine that keeps it.
type holding struct {
	g      *Gate
	req    api.LeaseRequest
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// release hangs up and waits for the watcher to finish, so the connection is closed when it returns.
func (h *holding) release() {
	h.once.Do(func() {
		h.cancel()
		<-h.done
	})
}

// watch holds the stream. When the hub closes it (a restart, a crash) the command is left alone and the lease is asked
// for again until it is granted or release is called. The person is told once, when the hub goes. If it cannot be
// granted again, nothing is stopped: the lease is only the hub's record and its order, and the command already runs.
func (h *holding) watch(ctx context.Context, s *client.LeaseStream) {
	defer close(h.done)
	told := false
	for {
		// Nothing is expected after `granted`. A frame this client does not know is from a newer hub and is skipped; only
		// the end of the stream, an error or an explicit `end` frame means the hub let go of the lease.
		for {
			name, _, err := s.Next()
			if err != nil || name == api.LeaseEndEvent {
				break
			}
		}
		s.Close()
		if ctx.Err() != nil {
			return
		}
		if !told {
			told = true
			h.g.say("idem: the hub went away; the command keeps running, and idem asks the hub for its lease again")
		}
		if s = h.again(ctx); s == nil {
			return
		}
	}
}

// again asks until the hub grants the lease. It returns nil when ctx ends first.
func (h *holding) again(ctx context.Context) *client.LeaseStream {
	pause := h.g.o.Retry
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pause):
		}
		pause = min(pause*2, maxRetry)
		s, err := h.g.c.OpenLease(ctx, h.req)
		if err != nil {
			continue
		}
		if untilGranted(s, nil) != nil {
			s.Close()
			continue
		}
		return s
	}
}
