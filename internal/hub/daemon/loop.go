package daemon

import (
	"context"
	"time"
)

// pulse is the loop the watchdog trusts. Each turn it touches the engine (which takes the engine's lock, so a wedged
// engine stops the stamps), releases the pins of ended runs, and stamps progress. A hub whose engine or whose own
// loop hangs stops stamping, and the watchdog exits it.
func (h *proc) pulse(ctx context.Context) {
	for {
		if h.o.OnPulse != nil {
			h.o.OnPulse()
		}
		runs := h.eng.Runs()
		errs := h.o.Pins.Sweep(runs)
		msg := ""
		if len(errs) > 0 {
			msg = errs[0].Error()
		}
		h.logChange("pins", msg)
		h.dog.Stamp()
		select {
		case <-ctx.Done():
			return
		case <-h.o.Clock.After(h.o.Pulse):
		}
	}
}

// drain stops the hub from taking or starting anything and waits for the working runs, at most limit. Runs that are
// still working at the limit stay as they are on disk; the next hub requeues them.
func (h *proc) drain(why string, limit time.Duration) {
	h.srv.Drain()
	h.eng.Pause()
	active := h.eng.Health().Active
	h.logf("%s: draining (%d working, up to %v)", why, active, limit)
	deadline := h.o.Clock.After(limit)
	for h.eng.Health().Active > 0 {
		select {
		case <-deadline:
			h.logf("drain limit reached with %d runs still working; they will requeue", h.eng.Health().Active)
			return
		case <-h.o.Clock.After(h.o.DrainPoll):
		}
	}
}
