package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/record"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/status"
)

// maxReason is how long the detail of a not-tested or error verdict may be. The final status reads
// "idem/1 tree=<40 hex> not tested: <detail>" in at most 140 characters, which leaves 75 for the detail.
const maxReason = 75

// verdictOf says how a run ended. The sync path decides the same things in app.PrePush; the hub has no hook to
// refuse, so each ending becomes one of the four verdicts the engine understands:
//
//   - pass: every job passed and a pass record vouches for it. The detail is the success line.
//   - failure: a job failed by itself. sched.Judge decides that, per job (runner.Result.Failed); a failure beats every
//     other ending, as it does in the hook, except a refusal (busy, or a memory kill again), which the hook puts first.
//   - not tested: the machine, not the code, ended the run (a clock, Docker, memory, a signal). The engine requeues it
//     once for each reason.
//   - error: a precondition a retry cannot change (no config, image not pinned, idem too old).
//
// A cancelled run answers not tested: the engine ignores it, and nothing may read as a pass.
func verdictOf(ctx context.Context, store record.Store, sha string, out *app.RunOutcome, err error) api.Verdict {
	if ctx.Err() != nil {
		return notTested("interrupted", "the run was stopped")
	}
	if load.IsRefusal(err) {
		// The machine ended the run (busy past limits.queue, or a job killed for memory again at 1.5 times its weight).
		// The runner marks that job failed (sched.VerdictResource counts as one), but the hook refuses such a run and
		// posts nothing, so the hub answers not tested, never a failure the code did not earn.
		return fromError(err, out != nil && out.Result != nil)
	}
	if out != nil && out.Result != nil && out.Config != nil {
		if failed := out.Result.Failed(out.Config.JobOrder); len(failed) > 0 {
			return failure(out.Tree, failed)
		}
	}
	if err != nil {
		return fromError(err, out != nil && out.Result != nil)
	}
	if out == nil || out.Result == nil {
		return notTested("no-result", "the run gave no result")
	}
	if !out.Result.OK {
		return notTested("no-verdict", "no job failed, but the run did not pass")
	}
	return pass(store, sha, out)
}

func failure(tree string, failed []string) api.Verdict {
	line := status.Format(status.Attestation{Tree: tree, Failed: failed})
	return api.Verdict{Kind: api.VerdictFailure, Detail: afterPrefix(line, tree)}
}

// pass reads the pass record the run wrote, as attest does, and words the success line from it.
func pass(store record.Store, sha string, out *app.RunOutcome) api.Verdict {
	p := store.ReadPass(sha)
	if p == nil || p.Tree != out.Tree {
		return notTested("records", "the run passed but left no pass record")
	}
	reused := ""
	if p.ReusedFrom != "" && p.ReusedFrom != sha {
		reused = p.ReusedFrom[:min(7, len(p.ReusedFrom))]
	}
	line := status.Format(status.Attestation{OK: true, Tree: out.Tree, Platform: p.Image.Platform, Version: p.Idem,
		Seconds: int(time.Duration(p.DurationMs) * time.Millisecond / time.Second), Reused: reused})
	return api.Verdict{Kind: api.VerdictPass, Detail: afterPrefix(line, out.Tree)}
}

// afterPrefix is what follows "idem/1 tree=<tree> " in a description.
func afterPrefix(line, tree string) string { return strings.TrimPrefix(line, "idem/1 tree="+tree+" ") }

// fromError maps the error a run ended with, when no job failed, to a verdict. ran says the jobs ran (there is a
// result): an error nobody names then came after them, from the records.
func fromError(err error, ran bool) api.Verdict {
	var (
		slow *runner.SlowError
		nt   *runner.NotTestedError
		res  *load.ResourceError
		busy *load.BusyError
	)
	switch {
	case errors.Is(err, runner.ErrInputsChanged):
		return failedPrecondition("inputs-changed", "image inputs changed; bump the image")
	case errors.Is(err, runner.ErrNotPinned):
		return failedPrecondition("not-pinned", "the image is not pinned; run idem image bump")
	case errors.Is(err, app.ErrTooOld):
		return failedPrecondition("idem-too-old", "idem is too old for this commit")
	case errors.Is(err, runner.ErrImageMissing):
		return notTested("image-missing", "the gate image is not on this machine")
	case errors.Is(err, app.ErrDockerDown):
		return notTested("docker-down", "Docker is not answering")
	case errors.Is(err, runner.ErrInterrupted):
		return notTested("interrupted", "the run was stopped")
	case errors.As(err, &res):
		return notTested("memory", fmt.Sprintf("%s was killed for memory %d times", res.Job, res.Attempts))
	case errors.As(err, &busy):
		return notTested("busy", "the machine stayed busy")
	case errors.As(err, &slow):
		return slowVerdict(slow)
	case errors.As(err, &nt):
		return notTestedJobs(nt)
	case runner.IsPrecondition(err):
		return failedPrecondition("precondition", err.Error())
	}
	// Before any job ran (no config at the commit, an unreadable tree) there is nothing a retry would change. After
	// the jobs ran it is idem's own write that failed (a record, a pass): the code is fine, so the run is not tested.
	if ran {
		return notTested("records", err.Error())
	}
	return failedPrecondition("precondition", err.Error())
}

// slowVerdict words a clock stopping a job. The reason is what stopped it, so the engine requeues a timeout once and a
// hang once.
func slowVerdict(e *runner.SlowError) api.Verdict {
	if len(e.Jobs) == 0 {
		return notTested("run-deadline", "the run ran out of time")
	}
	j := e.Jobs[0]
	reason, text := "run-deadline", j.Name+" ran out of time"
	switch j.Stop {
	case runner.StopTimeout:
		reason, text = "timeout", fmt.Sprintf("%s too slow (%s timeout)", j.Name, j.Limit)
	case runner.StopNoProgress:
		reason, text = "no-progress", fmt.Sprintf("%s made no progress for %s", j.Name, j.Limit)
	}
	if more := len(e.Jobs) - 1; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return notTested(reason, text)
}

// notTestedJobs words jobs that idem or Docker could not run. A Docker start failure is its own reason.
func notTestedJobs(e *runner.NotTestedError) api.Verdict {
	reason := "idem"
	if strings.Contains(e.Reason, "docker could not start") {
		reason = "docker"
	}
	return notTested(reason, strings.Join(e.Jobs, ",")+": "+e.Reason)
}

func notTested(reason, detail string) api.Verdict {
	return api.Verdict{Kind: api.VerdictNotTested, Reason: reason, Detail: oneLine(detail)}
}

func failedPrecondition(reason, detail string) api.Verdict {
	return api.Verdict{Kind: api.VerdictError, Reason: reason, Detail: oneLine(detail)}
}

// oneLine puts text on one line and cuts it to maxReason characters, ending in "…" when it cuts.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= maxReason {
		return s
	}
	return strings.TrimRight(string(r[:maxReason-1]), " ") + "…"
}
