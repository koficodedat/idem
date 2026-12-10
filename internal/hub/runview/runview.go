// Package runview is how the hub's runs read to a person and to a script: the lines the pre-push hook, `idem submit`
// and `idem wait` print, the exit codes they map outcomes to, and the follower that streams a run to its verdict.
package runview

import (
	"fmt"
	"strings"

	"github.com/koficodedat/idem/internal/hub/api"
)

// Exit codes of `idem wait` (plan 3.3).
const (
	ExitPass      = 0
	ExitFailed    = 1
	ExitNotTested = 3   // not tested, or an error: the machine gave no verdict
	ExitCancelled = 4   // cancelled, or superseded by a newer push
	ExitTimeout   = 124 // `--timeout` ended first; the run goes on
)

// Exit maps an outcome to the exit code of `idem wait`.
func Exit(o api.Outcome) int {
	switch o {
	case api.OutcomePass:
		return ExitPass
	case api.OutcomeFailure:
		return ExitFailed
	case api.OutcomeCancelled, api.OutcomeSuperseded:
		return ExitCancelled
	}
	return ExitNotTested
}

// PushExit maps an outcome to the exit code of a held push: pass, failure, or not tested (design §5). A cancelled run
// tested nothing, so it is "not tested" too.
func PushExit(o api.Outcome) int {
	switch o {
	case api.OutcomePass:
		return ExitPass
	case api.OutcomeFailure:
		return ExitFailed
	}
	return ExitNotTested
}

// Short is the seven-character form of a sha.
func Short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// subject is "3f1c2ab (feature-x)", or the sha alone when the run has no branch.
func subject(r api.Run) string {
	if b := r.Branch(); b != "" {
		return Short(r.Sha) + " (" + b + ")"
	}
	return Short(r.Sha)
}

// where says how far a run is from starting.
func where(r api.Run, position int) string {
	switch {
	case r.Outcome != api.OutcomeNone:
		return "finished, " + string(r.Outcome)
	case position > 0:
		return fmt.Sprintf("#%d in the queue", position)
	case r.State == api.StateQueued:
		return "queued"
	case r.State == api.StatePreparing:
		return "starting"
	}
	return string(r.State)
}

// Block is what a submit prints: one line about the run and one about what happens next. push says whether a git
// push is waiting to go ahead.
func Block(resp api.SubmitResponse, push bool) string {
	r := resp.Run
	var head string
	switch {
	case resp.Duplicate:
		head = fmt.Sprintf("idem: %s already has run %s: %s", subject(r), r.ID, where(r, resp.Position))
	case r.State == api.StateQueued && resp.Position > 0:
		head = fmt.Sprintf("idem: queued %s · #%d in the queue · run %s", subject(r), resp.Position, r.ID)
	default:
		head = fmt.Sprintf("idem: started %s · %s · run %s", subject(r), where(r, 0), r.ID)
	}
	next := "idem: the result arrives as the `idem` status once the commit is on GitHub. Follow it: idem wait " + Short(r.Sha)
	if push {
		next = "idem: the push goes ahead; the result arrives as the `idem` status. Follow it: idem wait " + Short(r.Sha)
	}
	out := head + "\n" + next + "\n"
	if line := pauseLine(resp); line != "" {
		out += line + "\n"
	}
	if resp.Warning != "" {
		out += "idem: note: " + resp.Warning + "\n"
	}
	return out
}

// HoldLine is what a held push (the default branch) prints before it waits.
func HoldLine(resp api.SubmitResponse) string {
	r := resp.Run
	line := fmt.Sprintf("idem: holding the push of %s until it is tested · %s · run %s", subject(r), where(r, resp.Position), r.ID)
	if p := pauseLine(resp); p != "" {
		line += "\n" + p
	}
	return line
}

// pauseLine says why a waiting run does not start, or is empty when the hub is not paused.
func pauseLine(resp api.SubmitResponse) string {
	if resp.Pause == nil || resp.Run.State != api.StateQueued {
		return ""
	}
	return "idem: paused: " + resp.Pause.Text + ". The run starts by itself when it clears; `idem doctor` has the fix"
}

// Verdict is the closing line of a run.
func Verdict(r api.Run) string {
	sha := Short(r.Sha)
	switch r.Outcome {
	case api.OutcomePass:
		return fmt.Sprintf("idem: passed %s (run %s)", sha, r.ID)
	case api.OutcomeFailure:
		return withDetail("idem: FAILED "+sha, r.Detail)
	case api.OutcomeCancelled:
		return withDetail("idem: cancelled "+sha, r.Detail)
	case api.OutcomeSuperseded:
		by := ""
		if r.SupersededBy != "" {
			by = " by " + Short(r.SupersededBy)
		}
		return "idem: superseded " + sha + by
	}
	return withDetail("idem: not tested "+sha, r.Detail)
}

func withDetail(head, detail string) string {
	if detail == "" {
		return head
	}
	return head + ": " + detail
}

// StillRunning is what `idem wait --timeout` prints when its own time ends first.
func StillRunning(r api.Run, position int) string {
	at := ""
	if position > 0 {
		at = fmt.Sprintf(", #%d in the queue", position)
	}
	return "idem: still running" + at + "; run idem wait " + Short(r.Sha) + " again"
}

// EventLine is one event as a line of progress, or "" when it has nothing to say.
func EventLine(ev api.Event) string {
	text := strings.TrimSpace(ev.Text)
	if text == "" && ev.Kind == api.EventState {
		text = string(ev.State)
	}
	if text == "" {
		return ""
	}
	return "idem: " + text
}
