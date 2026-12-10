// Package connect builds the client options every idem command uses to reach the hub on this machine: the socket in
// the state directory, and, when the hub's service file is installed, the one command that asks the service manager
// to start it (plan 3.4).
package connect

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/hub/service"
)

// Options point at the hub socket of the current state directory.
func Options() (client.Options, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return client.Options{}, err
	}
	return client.Options{Socket: paths.Socket(dir)}, nil
}

// Platform is the machine's service manager: where its service file lives and how it starts the hub.
func Platform() service.Platform {
	home, _ := os.UserHomeDir()
	return service.Platform{GOOS: runtime.GOOS, Home: home, UID: os.Getuid()}
}

// EnsureOptions are Options plus the start command. Start is empty when no service file is installed: the client then
// starts nothing and fails closed.
func EnsureOptions() (client.EnsureOptions, error) {
	o, err := Options()
	if err != nil {
		return client.EnsureOptions{}, err
	}
	eo := client.EnsureOptions{Options: o, Runner: ExecRunner{}}
	p := Platform()
	if p.Home != "" {
		if _, err := os.Stat(p.FilePath()); err == nil {
			eo.Start = p.StartCmd()
		}
	}
	return eo, nil
}

// ExecRunner runs real commands. Only the service manager's own start, stop and restart commands go through it.
type ExecRunner struct{}

// Run runs the command and returns its combined output in the error when it fails.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}
