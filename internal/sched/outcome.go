package sched

// Outcome classes (design §4.8.6). A non-pass is only a gate failure when the machine was not part of the story.
const (
	OutcomePass          = "pass"
	OutcomeGate          = "gate"               // the code or test failed on a machine with room to spare
	OutcomeLoadAffected  = "load-affected"      // failed or timed out while the host was over its ceiling, or with a reduced grant
	OutcomeResource      = "resource"           // out of memory or disk: the job did not get what it needed
	OutcomeCancelledDead = "cancelled-deadline" // limits.run ended the run before all jobs finished
	OutcomeBusy          = "machine-busy"       // enforce: no room within limits.queue; never a gate failure or a pass
	OutcomeNotTested     = "not-tested"         // no verdict: Docker could not start a container, a clock or a signal stopped it (design §7.1)
)

// Facts is what Classify needs to know about a finished run.
type Facts struct {
	OK bool
	// Busy is a run refused for room: it waited limits.queue and never got the machine.
	Busy bool
	// NotTested is a run in which no job failed by itself and Docker could not start a job's container, a clock (the
	// job's timeout or limits.run) stopped a job, or a signal ended the run; or a job line a clock stopped.
	NotTested bool
	// DeadlineHit is limits.run ending the run (not the user cancelling).
	DeadlineHit bool
	// ResourceExhausted is an OOM-killed container or an out-of-space error.
	ResourceExhausted bool
	// HostBusy is the host over the ceiling in CPU or memory when the failure happened (or through the run).
	HostBusy bool
	// Reduced is a job that ran with less CPU than it asked for (a reduced grant, design §4.8.3), or a run with such
	// a job that failed.
	Reduced bool
}

// Classify says how a run ended. Pure. Order matters: an OOM is the job's own resource need whatever else was
// going on; the run deadline is reported as such even on a busy machine; only then does load colour a failure: a
// host over the ceiling, or a job that ran with a reduced grant (design §4.8.6).
func Classify(f Facts) string {
	switch {
	case f.OK:
		return OutcomePass
	case f.Busy:
		return OutcomeBusy
	case f.NotTested:
		return OutcomeNotTested
	case f.ResourceExhausted:
		return OutcomeResource
	case f.DeadlineHit:
		return OutcomeCancelledDead
	case f.HostBusy, f.Reduced:
		return OutcomeLoadAffected
	default:
		return OutcomeGate
	}
}
