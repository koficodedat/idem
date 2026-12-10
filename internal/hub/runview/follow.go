package runview

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
)

// Follower streams one run to its outcome. It has no time limit of its own: the context ends it.
type Follower struct {
	Client *client.Client
	// Reconnect finds the hub again after a stream broke (the hub restarted). Nil: a broken stream is an error.
	Reconnect func(context.Context) (*client.Client, error)
	Emit      func(line string) // gets each progress line
	Retry     time.Duration     // pause before reconnecting; default 1 s
	// Stalls is how many streams in a row may end with nothing new before Follow gives up; default DefaultStalls.
	Stalls int
	// OnEvent, when set, gets each event the first time it arrives, before its line is emitted. A stream that is
	// followed again does not repeat the events already given.
	OnEvent func(api.Event)
}

// DefaultStalls is how many streams in a row may bring no new event before Follow stops trying.
const DefaultStalls = 5

func (f *Follower) emit(line string) {
	if line != "" && f.Emit != nil {
		f.Emit(line)
	}
}

// Follow prints the run's events and returns the run once its outcome is decided. A stream that stops early is
// followed again: the hub replays the log from the start, and the lines already printed are skipped. An unknown run,
// or a hub that cannot be reached again, ends it with an error.
func (f *Follower) Follow(ctx context.Context, id string) (api.Run, error) {
	c := f.Client
	seen, stalled := 0, 0
	for {
		n := 0
		run, err := c.Events(ctx, id, func(ev api.Event) {
			if n++; n > seen {
				if f.OnEvent != nil {
					f.OnEvent(ev)
				}
				f.emit(EventLine(ev))
			}
		})
		if err == nil {
			return run, nil
		}
		if cerr := ctx.Err(); cerr != nil {
			return api.Run{}, cerr
		}
		var se *client.StatusError
		if f.Reconnect == nil || errors.As(err, &se) {
			return api.Run{}, err
		}
		if n > seen {
			stalled = 0 // this stream brought news, so the hub is working
		} else if stalled++; stalled >= f.stalls() {
			return api.Run{}, fmt.Errorf("the event stream failed %d times in a row with nothing new: %w", stalled, err)
		}
		seen = max(seen, n)
		if err := f.pause(ctx); err != nil {
			return api.Run{}, err
		}
		next, rerr := f.Reconnect(ctx)
		if rerr != nil {
			return api.Run{}, rerr
		}
		c = next
	}
}

func (f *Follower) stalls() int {
	if f.Stalls <= 0 {
		return DefaultStalls
	}
	return f.Stalls
}

func (f *Follower) pause(ctx context.Context) error {
	d := f.Retry
	if d <= 0 {
		d = time.Second
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
