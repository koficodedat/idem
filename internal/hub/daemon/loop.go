package daemon

import (
	"context"
	"time"
)

// pulse is the loop the watchdog trusts. Each turn it touches the engine (which takes the engine's lock, so a wedged
// engine stops the stamps), releases the pins of ended runs, and stamps progress. A hub whose engine or whose own
// loop hangs stops stamping, and the watchdog exits it. Sweep stamps as it works, so a long sweep is not a stall.
func (h *proc) pulse(ctx context.Context) {
	for {
		if h.o.OnPulse != nil {
			h.o.OnPulse()
		}
		runs := h.eng.Runs()
		errs := h.o.Pins.Sweep(runs, h.dog.Stamp)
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

// retire forgets finished runs older than the retention window, now and then every PruneEvery.
func (h *proc) retire(ctx context.Context) {
	for {
		cutoff := h.o.Clock.Now().Add(-h.o.keepFor())
		n, err := h.eng.Prune(cutoff)
		if n > 0 {
			h.logf("forgot %d finished run(s) older than %v", n, h.o.keepFor().Round(time.Minute))
		}
		if err != nil {
			h.logChange("retention", err.Error())
		} else {
			h.logChange("retention", "")
		}
		select {
		case <-ctx.Done():
			return
		case <-h.o.Clock.After(h.o.PruneEvery):
		}
	}
}

// unwind waits, at most UnwindWait, for the workers told to stop to come back. A worker that was cut off by the drain
// limit removes its containers and its network only after its context ends, and a hub that exits first leaves them
// running until the next hub starts and sweeps them. The run stays as it is on disk either way.
func (h *proc) unwind() {
	deadline := h.o.Clock.After(h.o.UnwindWait)
	for h.eng.Workers() > 0 {
		select {
		case <-deadline:
			h.logf("%d interrupted runs did not finish cleaning up in %v; the next hub sweeps what they left", h.eng.Workers(), h.o.UnwindWait)
			return
		case <-h.o.Clock.After(h.o.DrainPoll):
		}
	}
}

// drain stops the hub from starting anything and waits for the working runs, at most limit. Runs that are still
// working at the limit stay as they are on disk; the next hub requeues them.
//
// A drain for a replaced binary still takes new submissions (plan 7.2): they are saved and pinned, and the next hub
// starts them. Only a stop (SIGTERM) refuses them. If a SIGTERM arrives during a longer drain, ctx ends, new
// submissions are refused from then on, and the wait is cut to TermDrain counted from that moment.
func (h *proc) drain(ctx context.Context, why string, limit time.Duration) {
	h.eng.Pause()
	stopping := ctx.Err() != nil
	if stopping {
		h.srv.Drain()
	}
	active := h.eng.Health().Active
	h.logf("%s: draining (%d working, up to %v)", why, active, limit)
	deadline := h.o.Clock.After(limit)
	term := ctx.Done()
	if stopping {
		term = nil
	}
	for h.eng.Health().Active > 0 {
		select {
		case <-deadline:
			h.logf("drain limit reached with %d runs still working; they will requeue", h.eng.Health().Active)
			h.srv.Drain()
			return
		case <-term:
			term = nil
			h.srv.Drain()
			h.logf("stop requested during the drain: refusing new runs, waiting up to %v more", h.o.TermDrain)
			if h.o.TermDrain < limit {
				deadline = h.o.Clock.After(h.o.TermDrain)
			}
		case <-h.o.Clock.After(h.o.DrainPoll):
		}
	}
	h.srv.Drain()
}
