package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/userconfig"
)

func hubStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Say whether the hub is running and what it is doing",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, _, err := clientOptions()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			c, res, err := client.Connect(cmd.Context(), opts)
			if err != nil {
				fmt.Fprintf(out, "hub: %s\n", describeDown(err))
				return &ExitError{Code: ExitFailed}
			}
			h := res.Hello
			fmt.Fprintf(out, "hub: running (pid %d), idem %s at %s\n", h.PID, h.Version, h.Binary)
			if res.Notice != "" {
				fmt.Fprintln(out, res.Notice)
			}
			if health, err := c.Health(cmd.Context()); err == nil {
				fmt.Fprintf(out, "runs: %d queued, %d working, %d posting; %d posts waiting\n", health.Queued, health.Active, health.Posting, health.Outbox)
				if p := health.Pause; p != nil {
					fmt.Fprintf(out, "dispatch: paused for %s: %s. Queued runs start by themselves when it clears (`idem doctor` has the fix)\n",
						age(time.Now(), p.Since), p.Text)
				}
			}
			fmt.Fprintln(out, schedulerLine())
			for _, ck := range h.Checks {
				state := "ok"
				if !ck.OK {
					state = "FAILED"
				}
				fmt.Fprintf(out, "check %s: %s%s\n", ck.Name, state, optional(ck.Detail))
			}
			return nil
		},
	}
}

// schedulerLine says what the user's scheduler mode means for the hub: the hub queues by the heavy lane and memory in
// every mode, because queueing is its job; the mode decides only whether containers get limits (design 4.10).
func schedulerLine() string {
	uc, err := userconfig.LoadDefault()
	if err != nil {
		uc = userconfig.Defaults() // the hub's worker does the same and says so in its own notes
	}
	limits := "no container limits"
	if uc.Scheduler == userconfig.Enforce {
		limits = "container limits are set"
	}
	return fmt.Sprintf("scheduler: %s (the hub queues by the heavy lane and memory in every mode; %s)", uc.Scheduler, limits)
}

func optional(detail string) string {
	if detail == "" {
		return ""
	}
	return " (" + detail + ")"
}

// describeDown turns a connection error into the words for the status line.
func describeDown(err error) string {
	var wedged *client.WedgedError
	switch {
	case errors.As(err, &wedged):
		return "not answering (it accepts connections but is stuck): idem hub restart"
	case client.IsDown(err):
		return "not running: idem hub start (or idem hub install once)"
	}
	return err.Error()
}

func hubLogsCmd() *cobra.Command {
	var n int
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Show the end of the hub's log",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, dir, err := clientOptions()
			if err != nil {
				return err
			}
			path := paths.Log(dir)
			f, err := os.Open(path)
			if err != nil {
				return &ExitError{Code: ExitFailed, Err: fmt.Errorf("no hub log yet: %w", err)}
			}
			defer f.Close()
			out := cmd.OutOrStdout()
			offset, err := printTail(f, out, n)
			if err != nil {
				return &ExitError{Code: ExitFailed, Err: err}
			}
			if follow {
				return followLog(cmd, f, out, offset)
			}
			return nil
		},
	}
	cmd.Flags().IntVarP(&n, "lines", "n", 50, "how many lines to show")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep showing new lines")
	return cmd
}

// tailWindow bounds how much of the log is read to find the last lines.
const tailWindow = 1 << 20

// printTail writes the last n lines of f and returns the offset where it stopped reading.
func printTail(f *os.File, w io.Writer, n int) (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	start := max(st.Size()-tailWindow, 0)
	buf := make([]byte, st.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	lines := strings.Split(strings.TrimRight(string(buf), "\n"), "\n")
	if start > 0 && len(lines) > 0 {
		lines = lines[1:] // the first line of a window is cut
	}
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
	return st.Size(), nil
}

// followLog prints what is appended after offset until the command's context ends.
func followLog(cmd *cobra.Command, f *os.File, w io.Writer, offset int64) error {
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		if line != "" {
			fmt.Fprint(w, line)
		}
		if err == nil {
			continue
		}
		select {
		case <-cmd.Context().Done():
			return nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}
