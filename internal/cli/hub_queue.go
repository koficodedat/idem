package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/runview"
	"github.com/koficodedat/idem/internal/status"
)

func newQueue() *cobra.Command {
	var asJSON, asURL bool
	c := &cobra.Command{
		Use:   "queue",
		Short: "Show the hub's running and waiting runs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, hello, err := connectHubHello(cmd.Context())
			if err != nil {
				return err
			}
			if asURL {
				link, err := pageLink(hello, "/")
				if err != nil {
					return &ExitError{Code: ExitUsage, Err: err}
				}
				fmt.Fprintln(cmd.OutOrStdout(), link)
				return nil
			}
			q, err := c.Queue(cmd.Context())
			if err != nil {
				return hubError(err)
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(q)
			}
			if err := printQueue(cmd.OutOrStdout(), q, time.Now()); err != nil {
				return err
			}
			// Host commands that hold or wait for the heavy lane are part of the queue. A hub that does not know leases
			// (an older one) answers with an error here, and the queue is complete without them.
			if l, err := c.Leases(cmd.Context()); err == nil && len(l.Leases) > 0 {
				return leaseTable(cmd.OutOrStdout(), l, time.Now())
			}
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	c.Flags().BoolVar(&asURL, "url", false, "print the address of the run page (with its token, when hub.yml has page-token) and nothing else")
	return c
}

// printQueue writes the running runs, then the waiting ones in the order they will start, then the post backlog.
func printQueue(w io.Writer, q api.Queue, now time.Time) error {
	if len(q.Running) == 0 && len(q.Queued) == 0 {
		fmt.Fprintln(w, "nothing is running or waiting")
	}
	if p := q.Pause; p != nil {
		fmt.Fprintf(w, "dispatch is paused for %s: %s. Runs that wait start by themselves when it clears.\n", age(now, p.Since), p.Text)
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if len(q.Running) > 0 {
		fmt.Fprintln(tw, "RUNNING\tREPO\tCOMMIT\tBRANCH\tSTATE\tCLASS\tFOR")
		for _, r := range q.Running {
			fmt.Fprintf(tw, "\t%s\t%s\t%s\t%s\t%s\t%s\n", repoName(r), runview.Short(r.Sha), r.Branch(), r.State, r.Class, age(now, started(r)))
		}
	}
	if len(q.Queued) > 0 {
		fmt.Fprintln(tw, "QUEUED\tREPO\tCOMMIT\tBRANCH\tCLASS\tWAITING\tAHEAD\tEXPECTED")
		for i, r := range q.Queued {
			place := i + 1
			if p := q.Place[r.ID]; p > 0 {
				place = p // the hub counts the working runs that wait for the heavy lane
			}
			fmt.Fprintf(tw, "#%d\t%s\t%s\t%s\t%s\t%s\t%d queued, %d running\t%s\n", place, repoName(r), runview.Short(r.Sha), r.Branch(), r.Class,
				age(now, r.Submitted), i, len(q.Running), expected(q, r.ID))
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if q.Outbox > 0 {
		fmt.Fprintf(w, "%d status post(s) waiting to reach GitHub\n", q.Outbox)
	}
	return nil
}

// expected is the wait the hub expects before the run's verdict: "~13m" as on the commit status, or "wait unknown".
// While the hub starts no runs it is the line the commit status shows: "queued · Docker is not answering".
func expected(q api.Queue, id string) string {
	if q.Pause != nil {
		return status.PausedText(q.Pause.Text)
	}
	ms, ok := q.WaitMs[id]
	if !ok {
		return "wait unknown"
	}
	return "~" + status.Wait(time.Duration(ms)*time.Millisecond)
}

func repoName(r api.Run) string {
	if r.Repo.Name != "" {
		return r.Repo.Name
	}
	return "-"
}

// started is when a run began, or when it was submitted if it has not reached running yet.
func started(r api.Run) time.Time {
	if !r.Started.IsZero() {
		return r.Started
	}
	return r.Submitted
}

// age is how long ago t was, to the second; a time in the future (the clock stepped) reads as 0s.
func age(now, t time.Time) string {
	d := now.Sub(t).Round(time.Second)
	if d < 0 || t.IsZero() {
		d = 0
	}
	return d.String()
}
