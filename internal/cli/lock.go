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

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/version"
)

// LockDir is the machine-wide lock directory: $XDG_STATE_HOME/idem/locks, else ~/.local/state/idem/locks.
func LockDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "idem", "locks")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "idem", "locks")
}

// HolderAlive: the holder's pid exists, its host command's process group still has a member, or one of its
// run's containers is running. When Docker can't be reached no container can be running, so that check says
// "gone"; only a timeout (Docker busy) is treated as alive, so a stopped Docker never pins a dead lock.
func HolderAlive(d *docker.CLI) lock.Alive {
	return func(h lock.Holder) bool {
		if docker.PIDAlive(h.PID) || (h.PGID > 0 && groupAlive(h.PGID)) {
			return true
		}
		if d == nil || h.RunID == "" {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		running, err := d.RunningForRun(ctx, h.RunID)
		if err != nil {
			return errors.Is(ctx.Err(), context.DeadlineExceeded)
		}
		return running
	}
}

func groupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// NewRunID is a short random run id.
func NewRunID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// stopGrace is how long a stopped command's group gets between SIGTERM and SIGKILL.
const stopGrace = 10 * time.Second

// stopGroup stops the command's process group, SIGTERM then SIGKILL after stopGrace, and returns how its leader
// exited. done receives the leader's Wait.
func stopGroup(pgid int, done <-chan error) error {
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case err := <-done:
		return err
	case <-time.After(stopGrace):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return <-done
	}
}

// DefaultLockTimeout is the timeout of `idem lock --heavy` when --timeout is not given (design §4.8.7).
const DefaultLockTimeout = 5 * time.Minute

// lockOptions are the lane flags of `idem lock`. Heavy is a plain boolean until the lane type exists.
type lockOptions struct {
	Heavy   bool
	Timeout time.Duration // set only with Heavy
}

// newLockOptions checks --heavy and --timeout. timeout is the flag's text, "" when not given.
func newLockOptions(heavy bool, timeout string) (lockOptions, error) {
	if timeout != "" && !heavy {
		return lockOptions{}, errors.New("--timeout is only for --heavy: add --heavy, or remove --timeout (a plain lock has no timeout)")
	}
	if !heavy {
		return lockOptions{}, nil
	}
	o := lockOptions{Heavy: true, Timeout: DefaultLockTimeout}
	if timeout != "" {
		d, err := config.ParseDuration(timeout)
		if err != nil {
			return lockOptions{}, fmt.Errorf("--timeout %q is not a duration like 5m or 90s", timeout)
		}
		// A holder older than lock.PIDReuse reads as stale (its pid was probably reused): its lock and lease would be
		// dropped while the command still ran.
		if d >= lock.PIDReuse {
			return lockOptions{}, fmt.Errorf("--timeout %s: with --heavy it must be under %dh", timeout, int(lock.PIDReuse.Hours()))
		}
		o.Timeout = d
	}
	return o, nil
}

func newLock() *cobra.Command {
	var cpu float64
	var mem, timeout string
	var heavy bool
	c := &cobra.Command{
		Use:   "lock <name> -- <command> [args...]",
		Short: "Run a host command under an exclusive lock shared with idem jobs",
		Long: "Runs the command while holding the machine-wide lock <name>, the same lock a job with\n" +
			"`exclusive: <name>` takes, so a repo's own scripts (for example a hosted e2e) never overlap idem's.\n" +
			"With --heavy the command takes the heavy lane and has a timeout (--timeout, default 5m): at it\n" +
			"idem stops the command's process group and exits 3.",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if cmd.ArgsLenAtDash() != 1 {
				return &ExitError{Code: ExitUsage, Err: errors.New("usage: idem lock <name> -- <command> [args...]")}
			}
			opts, err := newLockOptions(heavy, timeout)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			if cmd.Flags().Changed("cpu") {
				if !(cpu >= config.MinWeightCPU && cpu <= config.MaxWeightCPU) {
					return &ExitError{Code: ExitUsage, Err: fmt.Errorf("--cpu %v is not between %v and %v", cpu, config.MinWeightCPU, float64(config.MaxWeightCPU))}
				}
				fmt.Fprintln(cmd.ErrOrStderr(), "idem: --cpu is ignored since 0.4")
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			wd, _ := os.Getwd()
			// The child runs in its own process group, recorded in the lock: if idem is killed outright the
			// lock stays held while the command it protects is still running.
			child := exec.Command(args[1], args[2:]...)
			child.Stdin, child.Stdout, child.Stderr = os.Stdin, cmd.OutOrStdout(), cmd.ErrOrStderr()
			child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			// A plain lock takes the light lane, --heavy the heavy one (design §4.8.7); neither learns it from history.
			me := lock.Holder{PID: os.Getpid(), RunID: NewRunID(), Repo: filepath.Base(wd), Heavy: opts.Heavy, Version: version.Version}
			job := &config.Job{Name: name, Heavy: &opts.Heavy}
			if cmd.Flags().Changed("cpu") || cmd.Flags().Changed("mem") {
				w := &config.Weight{Mem: load.DefaultWeight.Mem}
				if cmd.Flags().Changed("cpu") {
					w.CPU = cpu
				}
				if cmd.Flags().Changed("mem") {
					n, err := config.ParseSize(mem)
					if err != nil {
						return &ExitError{Code: ExitUsage, Err: fmt.Errorf("--mem %q is not a size like 4g or 512m", mem)}
					}
					w.Mem = n
				}
				job.Weight = w
			}
			release, err := lock.Acquire(ctx, LockDir(), name, me, HolderAlive(&docker.CLI{}), func(s string) {
				fmt.Fprintln(cmd.ErrOrStderr(), "idem: "+s)
			})
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: fmt.Errorf("lock %s: %w", name, err)}
			}
			defer release()
			// The command is counted on the machine (design §4.8.7). Observe never waits; a scheduler that is off
			// or whose files cannot be written leaves the command to run as before.
			// A waiter reaps a gone holder's containers (design §4.8.3); the host id is read only when there is one.
			stateDir := filepath.Dir(LockDir())
			reap := func(ctx context.Context, runID string) {
				app.ReapWith(&docker.CLI{Host: docker.HostID(stateDir)})(ctx, runID)
			}
			mon := app.NewMonitor(app.MonitorSpec{StateDir: stateDir, Repo: me.Repo, RunID: me.RunID, Version: version.Version,
				Alive: HolderAlive(&docker.CLI{}), Now: time.Now, ReapRun: reap})
			mon.Sha = ""
			// With a hub answering, the command takes its turn from the hub's order; the scheduler's files still count it
			// and the exclusive lock above still excludes sync runs and older idem binaries. No hub: nothing changes.
			if mon.Enabled() {
				mon.Leaser = hubLeaser(ctx, "lock", wd, cmd.ErrOrStderr())
			}
			mon.Start()
			defer mon.Stop()
			slot, err := mon.Enter(ctx, job, true, func(why string) { fmt.Fprintln(cmd.ErrOrStderr(), "idem: waiting for the machine: "+why) })
			if err != nil {
				var busy *load.BusyError
				if errors.As(err, &busy) {
					return &ExitError{Code: ExitRefused, Err: err} // the command did not run
				}
				return &ExitError{Code: ExitUsage, Err: err}
			}
			// The facts its metrics line records (design §4.8.9). A native command can reach the network.
			end := load.JobEnd{NotStarted: true, Net: true}
			defer func() { slot.Done(end) }()
			if err := child.Start(); err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			end.NotStarted = false
			if err := lock.SetPGID(LockDir(), name, child.Process.Pid); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "idem: could not record the command's process group:", err)
			}
			slot.SetPGID(child.Process.Pid)
			done := make(chan error, 1)
			go func() { done <- child.Wait() }()
			// Only --heavy has a timeout (design §4.8.7); a nil channel never fires.
			var timedOut <-chan time.Time
			if opts.Heavy {
				t := time.NewTimer(opts.Timeout)
				defer t.Stop()
				timedOut = t.C
			}
			var werr error
			select {
			case werr = <-done:
			case <-ctx.Done():
				stop() // a second Ctrl-C now kills idem itself
				end.Stop = runner.StopInterrupt
				werr = stopGroup(child.Process.Pid, done)
			case <-timedOut:
				end.Stop = runner.StopTimeout
				werr = stopGroup(child.Process.Pid, done)
			}
			// The leader has exited; descendants it left (a server, a browser) may still run. The lock is
			// released (deferred) only once the whole group is gone.
			lock.ReapGroup(child.Process.Pid, 10*time.Second)
			if end.Stop == runner.StopTimeout {
				// Exit 3, as for a run the machine could not take: the command did not finish (design §4.8.7).
				return &ExitError{Code: ExitRefused, Err: fmt.Errorf("%s: stopped at its %s timeout (--timeout)", name, opts.Timeout)}
			}
			var ee *exec.ExitError
			switch {
			case end.Stop != "":
				// idem stopped it: how it then exited says nothing of the command (one that traps SIGTERM exits 0).
			case werr == nil:
				end.OK, end.Exit = true, new(int)
			case errors.As(werr, &ee):
				// A signal idem did not send (SIGSEGV, SIGABRT) is the command's own failure: Go reports it as -1,
				// which is recorded as is, as a job's native step records it.
				code := ee.ExitCode()
				end.Exit = &code
			}
			if errors.As(werr, &ee) {
				return &ExitError{Code: ee.ExitCode()}
			}
			if werr != nil {
				return &ExitError{Code: ExitUsage, Err: werr}
			}
			return nil
		},
	}
	c.Flags().Float64Var(&cpu, "cpu", 0, "ignored since 0.4 (accepted so existing scripts keep working)")
	c.Flags().BoolVar(&heavy, "heavy", false, "take the heavy lane; the command then has a timeout (--timeout)")
	c.Flags().StringVar(&timeout, "timeout", "", "with --heavy, stop the command after this long (default 5m, under 6h)")
	c.Flags().StringVar(&mem, "mem", "", "memory the command is expected to use, like 4g (default: learned, else 1g)")
	return c
}
