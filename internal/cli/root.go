// Package cli wires idem's commands.
package cli

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/version"
)

// Exit codes (design §5).
const (
	ExitOK      = 0
	ExitFailed  = 1 // a gate failed
	ExitUsage   = 2 // usage, config or precondition error
	ExitRefused = 3 // records can't vouch for this commit
)

// ExitError carries a process exit code out of a command.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit %d", e.Code)
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

// NewRoot returns the idem root command.
func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "idem",
		Short:         "Same commit, same result, on any machine.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newVersion(), newImage(), newLock(), newVerify(), newRun(), newAttest(), newStatus(), newHook(), newHooks(), newCache(), newDoctor(), newInit(), newLoad(), newReport(), newPostDeploy(), newHub(), newSubmit(), newWait(), newWatch(), newQueue())
	return root
}

func newVersion() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the idem version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "idem %s\n", version.Version)
			return err
		},
	}
}

// Execute runs the root command with args and returns the process exit code.
// Errors are printed to stderr as "idem: <message>".
func Execute(args []string, stdout, stderr io.Writer) int {
	root := NewRoot()
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	err := root.Execute()
	if err == nil {
		return ExitOK
	}
	var exit *ExitError
	if errors.As(err, &exit) {
		if exit.Err != nil {
			fmt.Fprintf(stderr, "idem: %v\n", exit.Err)
		}
		return exit.Code
	}
	fmt.Fprintf(stderr, "idem: %v\n", err)
	return ExitUsage
}
