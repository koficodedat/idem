package runview

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/runlog"
)

// DefaultWatchPoll is how often a Watch looks at the log of a job that runs.
const DefaultWatchPoll = 400 * time.Millisecond

// Watch follows one run like a Follower, and between the progress lines it prints the live log of the jobs that run:
// each new line of a job's log, as "<job> | <line>". It reads the logs from the run's own log directory, so it works on
// the machine that runs the hub. It never changes the run: ending the watch (the context) leaves the run going.
//
// A run that is already decided is replayed without its logs. Jobs that had ended before the watch looked are not read,
// so a watch that joins late shows what is running, not what is over.
type Watch struct {
	Client    *client.Client
	Reconnect func(context.Context) (*client.Client, error)
	// Emit gets every line, progress and log, one at a time.
	Emit func(line string)
	// Poll is how often logs are read; default DefaultWatchPoll.
	Poll time.Duration
	// Stalls is passed to the Follower.
	Stalls int

	mu      sync.Mutex
	events  []api.Event
	cursors map[string]*runlog.Cursor
	done    map[string]bool
	seen    bool // the first look has happened: later, a job that ended has its log read to the end
	client  *client.Client
}

func (w *Watch) say(line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.emitLocked(line)
}

func (w *Watch) emitLocked(line string) {
	if w.Emit != nil {
		w.Emit(line)
	}
}

// Run follows the run to its outcome and returns it, or returns the context's error when the watch is ended first.
func (w *Watch) Run(ctx context.Context, id string) (api.Run, error) {
	w.cursors, w.done, w.client = map[string]*runlog.Cursor{}, map[string]bool{}, w.Client
	start, err := w.Client.Get(ctx, id)
	if err != nil {
		return api.Run{}, err
	}
	f := &Follower{Client: w.Client, Emit: w.say, Stalls: w.Stalls, OnEvent: w.keep}
	if w.Reconnect != nil {
		f.Reconnect = func(ctx context.Context) (*client.Client, error) {
			c, err := w.Reconnect(ctx)
			if err == nil {
				w.mu.Lock()
				w.client = c
				w.mu.Unlock()
			}
			return c, err
		}
	}
	tctx, stop := context.WithCancel(ctx)
	tailed := make(chan struct{})
	go func() {
		defer close(tailed)
		if start.Outcome == api.OutcomeNone {
			w.tail(tctx, id)
		}
	}()
	run, ferr := f.Follow(ctx, id)
	stop()
	<-tailed
	if ferr == nil && start.Outcome == api.OutcomeNone {
		w.drain(run)
	}
	return run, ferr
}

func (w *Watch) keep(ev api.Event) {
	w.mu.Lock()
	w.events = append(w.events, ev)
	w.mu.Unlock()
}

func (w *Watch) poll() time.Duration {
	if w.Poll > 0 {
		return w.Poll
	}
	return DefaultWatchPoll
}

// tail reads the logs of the jobs that run until ctx ends.
func (w *Watch) tail(ctx context.Context, id string) {
	t := time.NewTicker(w.poll())
	defer t.Stop()
	for {
		w.mu.Lock()
		c := w.client
		w.mu.Unlock()
		if run, err := c.Get(ctx, id); err == nil {
			w.read(run, false)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// drain reads what the jobs wrote after the last look, once the run has ended.
func (w *Watch) drain(run api.Run) { w.read(run, true) }

// read gives each job's new log lines to Emit. ended says the run is over: every job's log is read to its end.
func (w *Watch) read(run api.Run, ended bool) {
	dir, ok := runlog.Dir(run)
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	first := !w.seen
	for _, j := range runlog.Jobs(w.events) {
		if j.State == runlog.StateWaiting || w.done[j.Name] {
			continue
		}
		if first && j.Finished() {
			w.done[j.Name] = true // over before the watch looked: not read
			continue
		}
		cur := w.cursors[j.Name]
		if cur == nil || cur.Dir != dir {
			cur = &runlog.Cursor{Dir: dir, Job: j.Name}
			w.cursors[j.Name] = cur
		}
		over := j.Finished() || ended
		text, err := cur.Next(over)
		if text != "" {
			for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
				w.emitLocked(j.Name + " | " + line)
			}
		}
		if over && err == nil && text == "" {
			w.done[j.Name] = true
		}
	}
	// The first look that finds jobs is the one that sets aside the jobs that were over already: the replay of the
	// events may not have reached the watch before its very first look.
	w.seen = w.seen || len(w.events) > 0 && len(runlog.Jobs(w.events)) > 0
}
