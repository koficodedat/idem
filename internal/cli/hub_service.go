package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/hub/service"
)

// installBinary picks the binary the service file names: the one given, or the running idem as its stable path. A
// build in a temp or go-build directory is refused unless the owner names it.
func (e hubEnv) installBinary(given string) (string, error) {
	if given != "" {
		if err := service.CheckExecutable(given); err != nil {
			return "", &ExitError{Code: ExitUsage, Err: err}
		}
		return given, nil
	}
	exe, err := e.Exe()
	if err != nil {
		return "", &ExitError{Code: ExitUsage, Err: err}
	}
	if err := service.RefuseTemp(exe, e.TmpDir); err != nil {
		return "", &ExitError{Code: ExitUsage, Err: err}
	}
	stable, err := service.StableBinary(exe, e.Eval)
	if err != nil {
		return "", &ExitError{Code: ExitUsage, Err: err}
	}
	if err := service.RefuseTemp(stable, e.TmpDir); err != nil {
		return "", &ExitError{Code: ExitUsage, Err: err}
	}
	return stable, nil
}

// hubInstallCmd only writes the service file. It never loads it: agents are not allowed to load launchd agents, so
// the owner runs the printed command.
func hubInstallCmd(env hubEnv) *cobra.Command {
	var binary string
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Write the launchd agent (macOS) or systemd user unit (Linux) that starts the hub",
		Long: "Writes the file and prints the one command that loads it. It does not run that command: you do.\n" +
			"The file runs the installed idem (the Homebrew symlink), never a build from a temp or go-build directory\n" +
			"unless you name one with --binary.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := env.platform()
			bin, err := env.installBinary(binary)
			if err != nil {
				return err
			}
			dir, err := paths.StateDir()
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			opts := service.FileOptions{Binary: bin, LogPath: paths.Log(dir)}
			if os.Getenv(paths.EnvStateDir) != "" {
				opts.StateDir = dir // the service must look where this shell looks
			}
			if d := os.Getenv(paths.EnvConfigDir); d != "" {
				opts.ConfigDir = d // and read the same hub.yml
			}
			path, err := service.Install(p, opts)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			if err := os.MkdirAll(dir, 0o700); err != nil { // launchd does not make the log's directory
				return &ExitError{Code: ExitFailed, Err: err}
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "wrote %s\n  it runs: %s hub run\n  log: %s\n\n", path, bin, paths.Log(dir))
			fmt.Fprintf(out, "To start the hub now and at every login, run this yourself:\n  %s\n", p.LoadHint())
			fmt.Fprintln(out, "idem does not load it for you.")
			return nil
		},
	}
	cmd.Flags().StringVar(&binary, "binary", "", "absolute path of the idem the service should run (default: this one)")
	return cmd
}

func hubUninstallCmd(env hubEnv) *cobra.Command {
	var removeFile bool
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Print the command that unloads the hub; with --remove-file also delete its service file",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := env.platform()
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "To stop the hub and keep it from starting at login, run this yourself:\n  %s\n", p.UnloadHint())
			if !removeFile {
				fmt.Fprintf(out, "The file %s stays. Add --remove-file to delete it (after you ran the command above).\n", p.FilePath())
				return nil
			}
			if err := service.RemoveFile(p); err != nil {
				return &ExitError{Code: ExitFailed, Err: err}
			}
			fmt.Fprintf(out, "removed %s\n", p.FilePath())
			return nil
		},
	}
	cmd.Flags().BoolVar(&removeFile, "remove-file", false, "delete the service file")
	return cmd
}

func hubStartCmd(env hubEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Ask the service manager to start the hub and wait until it answers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := env.platform()
			if _, err := os.Stat(p.FilePath()); err != nil {
				return &ExitError{Code: ExitFailed, Err: fmt.Errorf("the hub is not installed: run `idem hub install` first (it prints the command that loads it)")}
			}
			opts, _, err := clientOptions()
			if err != nil {
				return err
			}
			_, res, err := client.Ensure(cmd.Context(), client.EnsureOptions{
				Options: opts, Runner: env.Runner, Start: p.StartCmd(), Wait: env.StartWait,
			})
			if err != nil {
				return &ExitError{Code: ExitFailed, Err: err}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "the hub is running (pid %d)\n", res.Hello.PID)
			if res.Notice != "" {
				fmt.Fprintln(cmd.OutOrStdout(), res.Notice)
			}
			return nil
		},
	}
}

func hubStopCmd(env hubEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Send SIGTERM to the hub: it waits up to 15 s for working runs, then exits",
		Long: "The hub stops taking new runs, starts none, and waits up to 15 s for the runs that are working. Runs still\n" +
			"working after that are cut off and requeue when the hub starts again. The service file has KeepAlive on, so the\n" +
			"service manager starts it again. To keep it off, run `idem hub uninstall`.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return signalHub(cmd, env, env.platform().TermCmd(),
				"sent SIGTERM: the hub waits up to 15 s for its working runs (the rest requeue) and exits; the service manager starts it again (KeepAlive). To keep it off: idem hub uninstall")
		},
	}
}

func hubRestartCmd(env hubEnv) *cobra.Command {
	var now bool
	cmd := &cobra.Command{
		Use:   "restart",
		Short: "Restart the hub; it waits up to 15 s for working runs, --now kills it at once",
		Long: "Sends SIGTERM. The hub waits up to 15 s for the runs that are working; any still working then are cut off and\n" +
			"requeue when the hub starts again. With --now the hub is killed at once and its working runs requeue.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := env.platform()
			if now {
				return signalHub(cmd, env, p.RestartNowCmd(), "restarted at once: runs that were working go back to the queue")
			}
			return signalHub(cmd, env, p.TermCmd(), "sent SIGTERM: the hub waits up to 15 s for its working runs (the rest requeue), exits, and the service manager starts it again")
		},
	}
	cmd.Flags().BoolVar(&now, "now", false, "kill the hub at once; its working runs requeue")
	return cmd
}

func signalHub(cmd *cobra.Command, env hubEnv, argv []string, done string) error {
	if err := env.Runner.Run(cmd.Context(), argv[0], argv[1:]...); err != nil {
		return &ExitError{Code: ExitFailed, Err: fmt.Errorf("%s: %w", strings.Join(argv, " "), err)}
	}
	fmt.Fprintln(cmd.OutOrStdout(), done)
	return nil
}
