package sched

// JobFacts is what is known about how a job ended. Each field has a field of its own in the job's metrics line
// (design §4.8.9), so a line can be judged again (the replay test).
type JobFacts struct {
	Mode        string // the scheduler mode: "off", "observe" or "enforce"
	Started     bool   // a step's container (or native process) started
	StartFailed bool   // Docker could not start a container (design §7.1)
	// Exit is the failing (or last) step's own exit code, when its container started and exited by itself. Nil when
	// something else ended it: a clock, a signal, a hang, a memory kill, or idem.
	Exit      *int
	Stop      string // what stopped the job before a verdict: "", "timeout", "run-deadline", "interrupt" or "no-progress"
	Hung      bool   // the hang rule fired (design §4.8.6)
	Net       bool   // the job can reach the network (network: true)
	OOM       bool   // a container was killed for memory
	IdemError bool   // idem or Docker failed, not the command (no log file, outputs not hashed...)
	Cancelled bool   // a queue limit after another job's failure stopped it while it worked (design §4.8.5)
}

// Verdict is what a job's end says about the code.
type Verdict string

// Verdicts.
const (
	VerdictPass      Verdict = "pass"
	VerdictFailure   Verdict = "failure"
	VerdictNotTested Verdict = "not-tested" // no verdict: the code was not tested to the end (design §7.1)
	VerdictResource  Verdict = "resource"   // killed for memory: the job did not get what it needed (design §4.8.6)
)

// Stops a job line can record.
const (
	stopTimeout     = "timeout"
	stopRunDeadline = "run-deadline"
	stopInterrupt   = "interrupt"
)

// Judge decides a job's verdict. It is the one place that does: pure, and the rules apply in this order.
//
//   - A job that never started, or whose container Docker could not start, is not tested.
//   - A job stopped because another job failed is not tested; the run is failed by that other job.
//   - A memory kill is a resource failure.
//   - A signal is not tested.
//   - With the scheduler off, a clock stop (the job's timeout or the run deadline) is a failure, as before §4.8.
//   - Any other stop is not tested: a clock (design §4.8.5), no progress with the network on (design §4.8.6), or a stop
//     this idem does not know.
//   - A hang with the network off is a failure; with the network on it is not tested (design §4.8.6).
//   - A step's own non-zero exit is a failure, even if idem then fails (copying artifacts, say). idem or Docker
//     failing is not tested; it only keeps a pass from being one.
//   - Then a step's own exit 0 is a pass. With no exit, nothing was tested.
func Judge(f JobFacts) Verdict {
	switch {
	case !f.Started || f.StartFailed:
		return VerdictNotTested
	case f.Cancelled:
		return VerdictNotTested
	case f.OOM:
		return VerdictResource
	case f.Stop == stopInterrupt:
		return VerdictNotTested
	case f.Mode == "off" && (f.Stop == stopTimeout || f.Stop == stopRunDeadline):
		return VerdictFailure
	case f.Stop != "":
		return VerdictNotTested
	case f.Hung && !f.Net:
		return VerdictFailure
	case f.Hung:
		return VerdictNotTested
	case f.Exit != nil && *f.Exit != 0:
		return VerdictFailure
	case f.IdemError:
		return VerdictNotTested
	case f.Exit != nil:
		return VerdictPass
	}
	return VerdictNotTested
}
