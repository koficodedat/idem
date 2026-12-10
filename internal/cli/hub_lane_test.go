package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// The hub's heavy lane is the machine's: the user config's heavy-lane and scheduler, read the way the store reads them.
func TestMachineLaneReadsTheUserConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if width, off := machineLane(); width != 1 || off {
		t.Errorf("no config: lane %d off %v, want the defaults 1 and on", width, off)
	}
	if err := os.MkdirAll(filepath.Join(dir, "idem"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "idem", "config.yml")
	if err := os.WriteFile(cfg, []byte("scheduler: enforce\nheavy-lane: 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if width, off := machineLane(); width != 3 || off {
		t.Errorf("lane %d off %v, want 3 and on", width, off)
	}
	if err := os.WriteFile(cfg, []byte("scheduler: off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, off := machineLane(); !off {
		t.Error("scheduler: off was not read")
	}
	if err := os.WriteFile(cfg, []byte("heavy-lane: many\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if width, off := machineLane(); width != 1 || off {
		t.Errorf("a broken config gave lane %d off %v, want the defaults (the worker's monitor says so and does the same)", width, off)
	}
}
