package client

import (
	"context"
	"errors"
	"time"
)

// Runner runs an external command. The only one the client uses is the service manager's start command, and tests
// never run a real one.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) error
}

// EnsureOptions are the options of Ensure.
type EnsureOptions struct {
	Options
	Runner Runner
	// Start is the command that asks the service manager to start the hub, for example
	// ["launchctl", "kickstart", "gui/501/dev.idem.hub"]. Nil when no service is installed: nothing is started.
	Start []string
	Wait  time.Duration // how long to wait for the hub after Start; default 5 s
	Poll  time.Duration // how often to look; default 100 ms
}

// Ensure connects to the hub and fails closed (plan 3.4). If nothing answers it runs Start once, then waits for hello
// up to Wait. A wedged hub is not started again: kicking a live process does nothing. It returns a *DownError when
// there is still no hub, and a *ProtoError when the hub speaks another protocol.
func Ensure(ctx context.Context, o EnsureOptions) (*Client, HelloResult, error) {
	c, res, err := Connect(ctx, o.Options)
	if err == nil {
		return c, res, nil
	}
	var we *WedgedError
	if errors.As(err, &we) {
		return nil, HelloResult{}, &DownError{Cause: err, Wedged: true}
	}
	if !IsDown(err) {
		return nil, HelloResult{}, err // a protocol error, or something else that is not "no hub"
	}
	down := &DownError{Cause: err}
	if len(o.Start) == 0 || o.Runner == nil {
		return nil, HelloResult{}, down
	}
	if kerr := o.Runner.Run(ctx, o.Start[0], o.Start[1:]...); kerr != nil {
		down.Kick = kerr
		return nil, HelloResult{}, down
	}
	return waitFor(ctx, o, down)
}

// waitFor polls for the hub until Wait is over.
func waitFor(ctx context.Context, o EnsureOptions, down *DownError) (*Client, HelloResult, error) {
	// One context bounds the whole wait, so a hello that is slow to answer cannot outlast Wait.
	ctx, cancel := context.WithTimeout(ctx, orDefault(o.Wait, 5*time.Second))
	defer cancel()
	tick := time.NewTicker(orDefault(o.Poll, 100*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, HelloResult{}, down
		case <-tick.C:
			c, res, err := Connect(ctx, o.Options)
			if err == nil {
				return c, res, nil
			}
			if end, _ := ctx.Deadline(); ctx.Err() != nil || !time.Now().Before(end) {
				return nil, HelloResult{}, down // the wait ran out during this probe: keep what the last full probe saw
			}
			down.Cause = err
			var we *WedgedError
			down.Wedged = errors.As(err, &we) // follows the latest probe, and clears when the socket is gone again
			if !IsDown(err) {
				return nil, HelloResult{}, err
			}
		}
	}
}
