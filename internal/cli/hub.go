package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/connect"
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
		Exe: os.Executable, Eval: filepath.EvalSymlinks, Runner: connect.ExecRunner{},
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
		hubStatusCmd(), hubLogsCmd(), hubLeasesCmd(),
		hubAddCmd(), hubRemoveCmd(), hubCancelCmd(),
	)
	return cmd
}
