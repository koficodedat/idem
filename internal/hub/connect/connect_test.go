package connect

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/hub/service"
)

func scratch(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "icn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestOptionsFollowTheStateDir(t *testing.T) {
	dir := scratch(t)
	t.Setenv(paths.EnvStateDir, dir)
	o, err := Options()
	if err != nil {
		t.Fatal(err)
	}
	if o.Socket != filepath.Join(dir, "hub.sock") {
		t.Errorf("socket %q", o.Socket)
	}
}

func TestOptionsRefuseARelativeStateDir(t *testing.T) {
	t.Setenv(paths.EnvStateDir, "relative")
	if _, err := Options(); err == nil {
		t.Fatal("want an error for a relative IDEM_STATE_DIR")
	}
}

// With no service file there is nothing to start: the hook fails closed instead of running a command.
func TestNoServiceFileMeansNothingToStart(t *testing.T) {
	t.Setenv("HOME", scratch(t))
	t.Setenv(paths.EnvStateDir, scratch(t))
	eo, err := EnsureOptions()
	if err != nil {
		t.Fatal(err)
	}
	if len(eo.Start) != 0 {
		t.Errorf("start command %v with no service file", eo.Start)
	}
	if eo.Runner == nil {
		t.Error("the runner must be set")
	}
}

func TestAServiceFileGivesTheStartCommand(t *testing.T) {
	home := scratch(t)
	t.Setenv("HOME", home)
	t.Setenv(paths.EnvStateDir, scratch(t))
	p := service.Platform{GOOS: runtime.GOOS, Home: home, UID: os.Getuid()}
	if err := os.MkdirAll(filepath.Dir(p.FilePath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.FilePath(), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	eo, err := EnsureOptions()
	if err != nil {
		t.Fatal(err)
	}
	if len(eo.Start) == 0 || !strings.Contains(strings.Join(eo.Start, " "), "dev.idem.hub") && !strings.Contains(strings.Join(eo.Start, " "), "idem-hub") {
		t.Errorf("start command %v", eo.Start)
	}
}
