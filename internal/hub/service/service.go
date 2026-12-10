// Package service writes the files that start the hub at login (plan 2.1) and names the commands that control it: a
// launchd agent on macOS, a systemd user unit on Linux.
//
// Nothing here loads or unloads a service. Install only writes a file. Loading it is the owner's act: the hub's
// install command prints the one command to run, and agents are not allowed to load launchd agents.
package service

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/koficodedat/idem/internal/hub/paths"
)

// FileOptions say what the service file should run.
type FileOptions struct {
	Binary   string // absolute path of the idem to run
	LogPath  string // where stdout and stderr go
	StateDir string // set only when it is not the default; the service passes it on as IDEM_STATE_DIR
	// ConfigDir is set only when IDEM_CONFIG_DIR was set; the service passes it on, so it reads the same hub.yml.
	ConfigDir string
}

// Platform is the system the service runs on. GOOS is "darwin" or "linux".
type Platform struct {
	GOOS string
	Home string
	UID  int
}

func (p Platform) darwin() bool { return p.GOOS == "darwin" }

// FilePath is where the service file lives.
func (p Platform) FilePath() string {
	if p.darwin() {
		return paths.PlistPath(p.Home)
	}
	return paths.SystemdUnitPath(p.Home)
}

// Render makes the service file's content.
func (p Platform) Render(o FileOptions) ([]byte, error) {
	switch p.GOOS {
	case "darwin":
		return Plist(o)
	case "linux":
		return SystemdUnit(o)
	}
	return nil, fmt.Errorf("the hub supports macOS and Linux, not %s", p.GOOS)
}

func (p Platform) target() string { return fmt.Sprintf("gui/%d/%s", p.UID, paths.Label) }

// StartCmd asks the service manager to start the hub if it is not running.
func (p Platform) StartCmd() []string {
	if p.darwin() {
		return []string{"launchctl", "kickstart", p.target()}
	}
	return []string{"systemctl", "--user", "start", paths.UnitName}
}

// RestartNowCmd kills a running hub at once and starts it again. Its runs are interrupted and requeue.
func (p Platform) RestartNowCmd() []string {
	if p.darwin() {
		return []string{"launchctl", "kickstart", "-k", p.target()}
	}
	return []string{"systemctl", "--user", "restart", paths.UnitName}
}

// TermCmd sends SIGTERM to the hub: it drains and exits, and the service manager starts it again (KeepAlive).
func (p Platform) TermCmd() []string {
	if p.darwin() {
		return []string{"launchctl", "kill", "SIGTERM", p.target()}
	}
	return []string{"systemctl", "--user", "kill", "--signal=SIGTERM", paths.UnitName}
}

// LoadHint is the command the owner runs once to load the installed file. We print it and never run it.
func (p Platform) LoadHint() string {
	if p.darwin() {
		return "launchctl bootstrap gui/$(id -u) " + shellQuote(p.FilePath())
	}
	return "systemctl --user enable --now " + paths.UnitName
}

// shellQuote makes s one safe word for a shell. A plain path stays as it is.
func shellQuote(s string) string {
	plain := s != ""
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/._-+=:@%,", c)
		plain = plain && ok
	}
	if plain {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// UnloadHint is the command the owner runs to unload the service.
func (p Platform) UnloadHint() string {
	if p.darwin() {
		return "launchctl bootout gui/$(id -u)/" + paths.Label
	}
	return "systemctl --user disable --now " + paths.UnitName
}

// Install writes the service file and returns its path. It does not load it.
func Install(p Platform, o FileOptions) (string, error) {
	data, err := p.Render(o)
	if err != nil {
		return "", err
	}
	path := p.FilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".idem-hub-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o644); err != nil { // launchd refuses a file that others can write
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}

// RemoveFile deletes the service file. A file that is not there is not an error.
func RemoveFile(p Platform) error {
	err := os.Remove(p.FilePath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
