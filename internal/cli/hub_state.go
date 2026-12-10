package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/connect"
	"github.com/koficodedat/idem/internal/hub/runview"
)

// statusRunsShown is how many of a commit's hub runs `idem status` lists, newest first.
const statusRunsShown = 3

// hubState is what `idem status` adds in a repo that sends its pushes to the hub.
type hubState struct {
	Runs  []api.Run `json:"runs,omitempty"`
	Error string    `json:"error,omitempty"`
	// Positions maps a queued run's id to its place in line.
	Positions map[string]int `json:"positions,omitempty"`
}

// hubStateFor asks the hub about sha. It is nil when the repo is not in hub mode. A hub that is down is a line in the
// answer, never an error: status must work without it.
func hubStateFor(ctx context.Context, a *app.App, sha string) *hubState {
	if !a.HubMode() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	o, err := connect.Options()
	if err != nil {
		return &hubState{Error: err.Error()}
	}
	c, _, err := client.Connect(ctx, o)
	if err != nil {
		return &hubState{Error: describeDown(err)}
	}
	runs, err := c.List(ctx, a.Repo.Dir, sha)
	if err != nil {
		return &hubState{Error: err.Error()}
	}
	s := &hubState{Runs: newestFirst(runs, statusRunsShown), Positions: map[string]int{}}
	if q, err := c.Queue(ctx); err == nil {
		for i, r := range q.Queued {
			s.Positions[r.ID] = i + 1
		}
	}
	return s
}

// newestFirst is the last n runs of an oldest-first list, reversed.
func newestFirst(runs []api.Run, n int) []api.Run {
	out := slices.Clone(runs)
	slices.Reverse(out)
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// printHubState writes the hub lines of `idem status`.
func printHubState(w io.Writer, s *hubState) {
	switch {
	case s == nil:
	case s.Error != "":
		fmt.Fprintf(w, "hub: %s\n", s.Error)
	case len(s.Runs) == 0:
		fmt.Fprintln(w, "hub: no run for this commit (idem submit sends one)")
	default:
		for _, r := range s.Runs {
			fmt.Fprintf(w, "hub: %s\n", hubRunLine(r, s.Positions[r.ID]))
		}
	}
}

// hubRunLine is one run as `idem status` says it.
func hubRunLine(r api.Run, position int) string {
	line := "run " + r.ID
	if b := r.Branch(); b != "" {
		line += " (" + b + ")"
	}
	switch {
	case r.Outcome == api.OutcomeNone && position > 0:
		return fmt.Sprintf("%s queued, #%d in the queue", line, position)
	case r.Outcome == api.OutcomeNone:
		return line + " " + string(r.State)
	case r.State == api.StateDone:
		return line + " " + string(r.Outcome) + "; the idem status is posted"
	}
	return line + " " + string(r.Outcome) + "; the idem status is not posted yet (" + runview.Short(r.Sha) + ")"
}
