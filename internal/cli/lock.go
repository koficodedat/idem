package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/lock"
)

// LockDir is the machine-wide lock directory: $XDG_STATE_HOME/idem/locks, else ~/.local/state/idem/locks.
func LockDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "idem", "locks")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "idem", "locks")
}

// HolderAlive: the holder's pid exists, or (when docker answers) one of its run's containers is running.
func HolderAlive(d *docker.CLI) lock.Alive {
	return func(h lock.Holder) bool {
		if docker.PIDAlive(h.PID) {
			return true
		}
		if d == nil || h.RunID == "" {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		running, err := d.RunningForRun(ctx, h.RunID)
		return err != nil || running // can't tell: assume live rather than break someone's run
	}
}

// NewRunID is a short random run id.
func NewRunID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newLock() *cobra.Command {
	return &cobra.Command{
		Use:   "lock <name> -- <command> [args...]",
		Short: "Run a host command under an exclusive lock shared with idem jobs",
		Long: "Runs the command while holding the machine-wide lock <name>, the same lock a job with\n" +
			"`exclusive: <name>` takes, so a repo's own scripts (for example a hosted e2e) never overlap idem's.",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if cmd.ArgsLenAtDash() != 1 {
				return &ExitError{Code: ExitUsage, Err: errors.New("usage: idem lock <name> -- <command> [args...]")}
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			wd, _ := os.Getwd()
			me := lock.Holder{PID: os.Getpid(), RunID: NewRunID(), Repo: filepath.Base(wd)}
			release, err := lock.Acquire(ctx, LockDir(), name, me, HolderAlive(&docker.CLI{}), func(s string) {
				fmt.Fprintln(cmd.ErrOrStderr(), "idem: "+s)
			})
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: fmt.Errorf("lock %s: %w", name, err)}
			}
			defer release()
			child := exec.Command(args[1], args[2:]...)
			child.Stdin, child.Stdout, child.Stderr = os.Stdin, cmd.OutOrStdout(), cmd.ErrOrStderr()
			if err := child.Start(); err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			done := make(chan error, 1)
			go func() { done <- child.Wait() }()
			var werr error
			select {
			case werr = <-done:
			case <-ctx.Done():
				_ = child.Process.Signal(syscall.SIGTERM)
				werr = <-done
			}
			var ee *exec.ExitError
			if errors.As(werr, &ee) {
				return &ExitError{Code: ee.ExitCode()}
			}
			if werr != nil {
				return &ExitError{Code: ExitUsage, Err: werr}
			}
			return nil
		},
	}
}
