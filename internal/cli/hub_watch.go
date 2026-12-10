package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/runview"
)

func newWatch() *cobra.Command {
	return &cobra.Command{
		Use:   "watch [commit|run-id]",
		Short: "Watch one hub run: its progress and the live log of its running jobs",
		Long: "Streams one run's progress lines and, between them, the live log of the jobs that are running (\"lint | ...\").\n" +
			"With no argument it watches the newest run of this repo; a commit or a run id picks another. It ends when the\n" +
			"run's outcome is decided and exits like `idem wait`: 0 passed, 1 failed, 3 not tested or error, 4 cancelled or\n" +
			"superseded. Ctrl-C ends the watch only and leaves the run going. The logs are read from this machine's disk, so\n" +
			"the hub must run here. A run that is already decided is shown without its logs.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			c, hello, err := connectHubHello(ctx)
			if err != nil {
				return err
			}
			var run api.Run
			if len(args) == 0 {
				run, err = newestRun(ctx, c)
			} else {
				run, err = pickRun(ctx, c, args[0], nil)
			}
			if err != nil {
				return err
			}
			link, _ := pageLink(hello, "/r/"+run.ID) // a page that is not bound, or a token not readable, says nothing here
			return watchFor(ctx, cmd, c, run, link)
		},
	}
}

// newestRun is the newest run of the repo the command runs in, whatever commit it is for.
func newestRun(ctx context.Context, c *client.Client) (api.Run, error) {
	a, err := app.Open(".", io.Discard)
	if err != nil {
		return api.Run{}, &ExitError{Code: ExitUsage, Err: errors.New("not in a git repository: name a commit or a run id (r-...)")}
	}
	runs, err := c.List(ctx, a.Repo.Dir, "")
	if err != nil {
		return api.Run{}, hubError(err)
	}
	if len(runs) == 0 {
		return api.Run{}, &ExitError{Code: ExitUsage, Err: errors.New("the hub has no run for this repo (idem submit sends one)")}
	}
	return runs[len(runs)-1], nil
}

// watchFor follows run until its outcome or an interrupt, then exits like `idem wait`.
// link is the run's page address (with the token, when the page asks for one), or "" when there is no page.
func watchFor(ctx context.Context, cmd *cobra.Command, c *client.Client, run api.Run, link string) error {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "idem: watching run %s (%s)\n", run.ID, runview.Short(run.Sha))
	if link != "" {
		fmt.Fprintf(out, "idem: run page: %s\n", link)
	}
	w := &runview.Watch{Client: c, Reconnect: reconnectHub, Emit: func(l string) { fmt.Fprintln(out, l) }}
	done, err := w.Run(ctx, run.ID)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		fmt.Fprintln(out, "idem: stopped watching; the run goes on")
		return &ExitError{Code: exitInterrupted}
	default:
		return hubError(err)
	}
	fmt.Fprintln(out, runview.Verdict(done))
	if code := runview.Exit(done.Outcome); code != runview.ExitPass {
		return &ExitError{Code: code}
	}
	return nil
}
