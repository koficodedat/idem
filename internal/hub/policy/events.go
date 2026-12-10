package policy

import (
	"fmt"
	"slices"

	"github.com/koficodedat/idem/internal/hub/api"
)

// forEvent returns what the event itself causes. Submitted and Tick cause nothing here: the rules that hold after
// every event (settle, dispatch) handle them.
func forEvent(runs []api.Run, ev Event) []Decision {
	switch e := ev.(type) {
	case Started:
		return started(runs, e)
	case Finished:
		return finished(runs, e)
	case Cancel:
		return cancel(runs, e)
	case BranchDeleted:
		return branchDeleted(runs, e)
	case Recovered:
		return recovered(runs)
	}
	return nil
}

func started(runs []api.Run, e Started) []Decision {
	if r, ok := find(runs, e.RunID); ok && r.State == api.StatePreparing {
		return []Decision{{Op: OpStart, RunID: r.ID}}
	}
	return nil
}

func finished(runs []api.Run, e Finished) []Decision {
	r, ok := find(runs, e.RunID)
	if !ok || !r.State.Active() {
		return nil // the run already ended (superseded, cancelled) or is not ours
	}
	v := e.Verdict
	switch v.Kind {
	case api.VerdictPass:
		return []Decision{{Op: OpFinish, RunID: r.ID, Outcome: api.OutcomePass, Detail: v.Detail}}
	case api.VerdictFailure:
		return []Decision{{Op: OpFinish, RunID: r.ID, Outcome: api.OutcomeFailure, Detail: v.Detail}}
	case api.VerdictNotTested:
		return notTested(r, v)
	}
	return []Decision{{Op: OpFinish, RunID: r.ID, Outcome: api.OutcomeError, Reason: v.Reason, Detail: notTestedText(v)}}
}

// notTested requeues the run once for each reason. The second time the same reason comes back, the run ends.
func notTested(r api.Run, v api.Verdict) []Decision {
	reason := v.Reason
	if reason == "" {
		reason = "unknown"
	}
	if r.Attempt >= MaxAttempts {
		return []Decision{{Op: OpFinish, RunID: r.ID, Outcome: api.OutcomeNotTested, Reason: "gave-up",
			Detail: fmt.Sprintf("not tested: gave up after %d attempts", MaxAttempts)}}
	}
	if !slices.ContainsFunc(r.Requeued, func(was string) bool { return sameReason(was, reason) }) {
		return []Decision{{Op: OpRequeue, RunID: r.ID, Reason: reason}}
	}
	return []Decision{{Op: OpFinish, RunID: r.ID, Outcome: api.OutcomeNotTested, Reason: reason, Detail: notTestedText(api.Verdict{Reason: reason, Detail: v.Detail})}}
}

// sameReason says whether two not-tested reasons count as one for the retry: "docker" and "docker-down" are both Docker
// failing the run, so a run Docker failed twice ends, whichever way each time was named.
func sameReason(a, b string) bool {
	if a == b {
		return true
	}
	isDocker := func(s string) bool { return s == api.ReasonDocker || s == api.ReasonDockerDown }
	return isDocker(a) && isDocker(b)
}

func notTestedText(v api.Verdict) string {
	text := v.Detail
	if text == "" {
		text = v.Reason
	}
	return "not tested: " + text
}

func cancel(runs []api.Run, e Cancel) []Decision {
	r, ok := find(runs, e.RunID)
	if !ok {
		return nil
	}
	d := Decision{RunID: r.ID, Outcome: api.OutcomeCancelled, Reason: "cancelled", Detail: "cancelled: by the owner"}
	switch {
	case r.State == api.StateQueued:
		d.Op = OpFinish
	case r.State.Active():
		d.Op = OpInterrupt
	default:
		return nil
	}
	return []Decision{d}
}

// branchDeleted drops the waiting runs of a branch. Never the default branch, and never a run that already started.
func branchDeleted(runs []api.Run, e BranchDeleted) []Decision {
	var out []Decision
	for _, r := range runs {
		if r.Repo.CommonDir != e.CommonDir || r.Ref != e.Ref || r.DefaultBranch || r.State != api.StateQueued {
			continue
		}
		out = append(out, Decision{Op: OpFinish, RunID: r.ID, Outcome: api.OutcomeCancelled, Reason: "branch-deleted", Detail: "cancelled: branch deleted"})
	}
	return out
}

// recovered handles what a restart leaves behind: runs that were active go back in the queue and count a restart,
// until they hit the cap.
func recovered(runs []api.Run) []Decision {
	var out []Decision
	for _, r := range runs {
		if !r.State.Active() {
			continue
		}
		if r.Restarts >= MaxRestarts {
			out = append(out, Decision{Op: OpFinish, RunID: r.ID, Outcome: api.OutcomeError, Reason: "restarted-too-often", Detail: "not tested: restarted too often"})
			continue
		}
		out = append(out, Decision{Op: OpRequeue, RunID: r.ID, Restart: true, Reason: "restart"})
	}
	return out
}
