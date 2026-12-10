package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
)

func hubLeasesCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "leases",
		Short: "List the leases `idem lock` and `idem run --native` hold at the hub, and which idem versions ask for them",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connectHub(cmd.Context())
			if err != nil {
				return err
			}
			list, err := c.Leases(cmd.Context())
			if err != nil {
				return hubError(err)
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(list)
			}
			return printLeases(cmd.OutOrStdout(), list, time.Now())
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return c
}

// printLeases writes the leases as a table, then who asked since the hub started.
func printLeases(w io.Writer, l api.LeaseList, now time.Time) error {
	if len(l.Leases) == 0 {
		fmt.Fprintln(w, "no leases held or waiting")
	} else if err := leaseTable(w, l, now); err != nil {
		return err
	}
	fmt.Fprint(w, seenText(l))
	return nil
}

// leaseTable writes one line for each lease. `idem queue` shows it under the runs.
func leaseTable(w io.Writer, l api.LeaseList, now time.Time) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "LEASE\tCLASS\tSTATE\tREPO\tHOLDER\tPID\tVERSION\tFOR")
	for _, x := range l.Leases {
		state := x.State
		if x.State == api.LeaseQueued && x.Place > 0 {
			state = fmt.Sprintf("queued #%d", x.Place)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", x.ID, x.Class, state, dash(x.Repo), x.Command, x.PID, dash(x.Version), age(now, x.Asked))
	}
	return tw.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// seenText says who has asked for leases since the hub started, and how many of those came from an idem older than the
// hub's own. It sees only idem versions that ask the hub for leases (0.7.0 on), so it is not the check for dropping the
// old scheduler files; `idem doctor` reads that from the files (doctor_store.go). It begins again when the hub restarts.
func seenText(l api.LeaseList) string {
	if len(l.Seen) == 0 {
		return ""
	}
	var parts []string
	old := 0
	for _, s := range l.Seen {
		parts = append(parts, fmt.Sprintf("idem %s: %d", s.Version, s.Count))
		if client.Older(s.Version, l.Hub) {
			old += s.Count
		}
	}
	text := "leases asked since the hub started: " + strings.Join(parts, ", ") + "\n"
	if old > 0 {
		text += fmt.Sprintf("%d from an idem older than the hub's %s\n", old, l.Hub)
	}
	return text
}
