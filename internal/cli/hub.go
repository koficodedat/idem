package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/hub/service"
)

// hubEnv is what the hub commands need from the machine. Tests replace it so that no real launchctl runs and no real
// home directory is touched.
type hubEnv struct {
	GOOS   string
	Home   string
	UID    int
	TmpDir string
	Exe    func() (string, error)       // the running executable, as the OS names it
	Eval   func(string) (string, error) // filepath.EvalSymlinks
	Runner client.Runner                // runs launchctl or systemctl
	// StartWait is how long `hub start` waits for the hub after the service manager starts it; default 5 s.
	StartWait time.Duration
	// Now is the clock for the once-a-minute "already running" line; default time.Now.
	Now func() time.Time
}

func (e hubEnv) now() time.Time {
	if e.Now == nil {
		return time.Now()
	}
	return e.Now()
}

func defaultHubEnv() hubEnv {
	home, _ := os.UserHomeDir()
	return hubEnv{
		GOOS: runtime.GOOS, Home: home, UID: os.Getuid(), TmpDir: os.TempDir(),
		Exe: os.Executable, Eval: filepath.EvalSymlinks, Runner: execRunner{},
	}
}

func (e hubEnv) platform() service.Platform {
	return service.Platform{GOOS: e.GOOS, Home: e.Home, UID: e.UID}
}

// clientOptions point at the hub socket of the current state directory.
func clientOptions() (client.Options, string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return client.Options{}, "", &ExitError{Code: ExitUsage, Err: err}
	}
	return client.Options{Socket: paths.Socket(dir)}, dir, nil
}

// execRunner runs real commands. Only `idem hub start|stop|restart` use it, and only with the service manager's
// own commands.
type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func newHub() *cobra.Command { return newHubWith(defaultHubEnv()) }

func newHubWith(env hubEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hub",
		Short: "The local hub: one queue for the CI gate of every repo on this machine",
		Long: "The hub is a background process that takes the commits your pushes name, runs their gate one after another\n" +
			"and posts the result as the `idem` status. `idem hub install` writes the file that starts it at login.",
	}
	cmd.AddCommand(
		hubRunCmd(env), hubInstallCmd(env), hubUninstallCmd(env),
		hubStartCmd(env), hubStopCmd(env), hubRestartCmd(env),
		hubStatusCmd(), hubLogsCmd(),
		hubAddCmd(), hubRemoveCmd(),
	)
	return cmd
}
