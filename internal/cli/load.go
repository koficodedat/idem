package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/report"
	"github.com/koficodedat/idem/internal/version"
)

func newLoad() *cobra.Command {
	var asJSON, watch bool
	c := &cobra.Command{
		Use:   "load",
		Short: "Show what the machine has, who is using it, and the queue (design §4.8)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			mon := app.NewMonitor(app.MonitorSpec{StateDir: app.StateDir(), Repo: "idem", RunID: "load", Version: version.Version, Alive: HolderAlive(&docker.CLI{}), Now: time.Now})
			w := cmd.OutOrStdout()
			for {
				sm, err := mon.Take(ctx)
				var problems []string
				if err != nil {
					problems = append(problems, err.Error())
				}
				snap := load.NewSnapshot(string(mon.Mode), mon.Ceiling*100, sm, mon.Store.Leases(), mon.Store.Waiting(), problems, time.Now())
				if asJSON {
					b, _ := json.Marshal(snap)
					fmt.Fprintln(w, string(b))
				} else {
					fmt.Fprint(w, snap.Text())
				}
				if !watch {
					return nil
				}
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(2 * time.Second):
				}
				if !asJSON {
					fmt.Fprintln(w, "\n"+"----")
				}
			}
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON (one object per line with --watch)")
	c.Flags().BoolVar(&watch, "watch", false, "refresh every 2 seconds until interrupted")
	return c
}

func newReport() *cobra.Command {
	var asJSON bool
	var since string
	c := &cobra.Command{
		Use:   "report",
		Short: "Summarize this machine's scheduler measurements (design §4.8.9)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := report.ParseSince(since)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			now := time.Now()
			lines, err := metrics.Read(filepath.Join(app.StateDir(), "metrics"), now.Add(-d))
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: errors.New("reading the metrics log: " + err.Error())}
			}
			r := report.Build(lines, now.Add(-d), now)
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(r)
			}
			fmt.Fprint(cmd.OutOrStdout(), r.Text())
			return nil
		},
	}
	c.Flags().StringVar(&since, "since", "7d", "period to report, like 36h, 7d or 2w")
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return c
}
