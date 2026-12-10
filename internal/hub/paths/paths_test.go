package paths

import (
	"path/filepath"
	"testing"
)

func TestStateDirDefaultsUnderHome(t *testing.T) {
	t.Setenv(EnvStateDir, "")
	got, err := stateDir("/Users/alpha")
	if err != nil {
		t.Fatal(err)
	}
	if want := "/Users/alpha/.local/state/idem/hub"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestStateDirEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(EnvStateDir, dir)
	got, err := StateDir()
	if err != nil || got != dir {
		t.Fatalf("got %q, %v; want %q", got, err, dir)
	}
}

func TestStateDirEnvMustBeAbsolute(t *testing.T) {
	t.Setenv(EnvStateDir, "relative/dir")
	if _, err := StateDir(); err == nil {
		t.Fatal("a relative IDEM_STATE_DIR must be refused: the hub and its clients may run in other directories")
	}
}

func TestStateDirNeedsAHome(t *testing.T) {
	if _, err := stateDir(""); err == nil {
		t.Fatal("no home and no override must be an error")
	}
}

func TestNamesLiveInTheStateDir(t *testing.T) {
	dir := "/state"
	if got := Socket(dir); got != filepath.Join(dir, "hub.sock") {
		t.Errorf("socket: %s", got)
	}
	if got := Log(dir); got != filepath.Join(dir, "hub.log") {
		t.Errorf("log: %s", got)
	}
}

func TestUnitPaths(t *testing.T) {
	if got := PlistPath("/Users/alpha"); got != "/Users/alpha/Library/LaunchAgents/dev.idem.hub.plist" {
		t.Errorf("plist: %s", got)
	}
	if got := SystemdUnitPath("/home/alpha"); got != "/home/alpha/.config/systemd/user/idem-hub.service" {
		t.Errorf("unit: %s", got)
	}
}
