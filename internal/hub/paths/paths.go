// Package paths says where the hub keeps its files: the state directory, the socket, the log, and the launchd and
// systemd files that start it. One place, so the daemon, the client and the install command agree.
package paths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// EnvStateDir overrides the state directory. Tests and a development hub always set it.
const EnvStateDir = "IDEM_STATE_DIR"

// EnvConfigDir overrides the idem config directory, the one that holds hub.yml.
const EnvConfigDir = "IDEM_CONFIG_DIR"

// ConfigDir is the idem config directory: $IDEM_CONFIG_DIR, else ~/.config/idem. Like StateDir it does not follow an
// XDG variable: launchd does not set it, so a shell and the agent would read different files.
func ConfigDir() (string, error) {
	home, _ := os.UserHomeDir()
	return configDir(home)
}

func configDir(home string) (string, error) {
	if d := os.Getenv(EnvConfigDir); d != "" {
		if !filepath.IsAbs(d) {
			return "", fmt.Errorf("%s must be an absolute path, got %q", EnvConfigDir, d)
		}
		return filepath.Clean(d), nil
	}
	if home == "" {
		return "", errors.New("cannot find the home directory for hub.yml; set " + EnvConfigDir)
	}
	return filepath.Join(home, ".config", "idem"), nil
}

// Label is the launchd label of the hub.
const Label = "dev.idem.hub"

// UnitName is the systemd user unit of the hub.
const UnitName = "idem-hub.service"

// StateDir is the hub's state directory: $IDEM_STATE_DIR, else ~/.local/state/idem/hub. It does not follow
// XDG_STATE_HOME: launchd does not set it, so a shell and the agent would disagree.
func StateDir() (string, error) {
	home, _ := os.UserHomeDir()
	return stateDir(home)
}

func stateDir(home string) (string, error) {
	if d := os.Getenv(EnvStateDir); d != "" {
		if !filepath.IsAbs(d) {
			return "", fmt.Errorf("%s must be an absolute path, got %q", EnvStateDir, d)
		}
		return filepath.Clean(d), nil
	}
	if home == "" {
		return "", errors.New("cannot find the home directory for the hub state; set " + EnvStateDir)
	}
	return filepath.Join(home, ".local", "state", "idem", "hub"), nil
}

// Socket is the unix socket inside the state directory.
func Socket(stateDir string) string { return filepath.Join(stateDir, "hub.sock") }

// PageToken is the file inside the state directory that holds the run page's token (hub.yml: page-token).
func PageToken(stateDir string) string { return filepath.Join(stateDir, "page-token") }

// Log is the hub's log file inside the state directory.
func Log(stateDir string) string { return filepath.Join(stateDir, "hub.log") }

// PlistPath is the launchd agent file for a home directory.
func PlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

// SystemdUnitPath is the systemd user unit file for a home directory.
func SystemdUnitPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", UnitName)
}
