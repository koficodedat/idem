package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// The hub's heavy lane is the machine's: the user config's heavy-lane, read the way the store reads it. The scheduler
// mode does not change it: the hub queues by the heavy lane and memory in off, observe and enforce alike.
func TestMachineLaneReadsTheUserConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if width := machineLane(); width != 1 {
		t.Errorf("no config: lane %d, want the default 1", width)
	}
	if err := os.MkdirAll(filepath.Join(dir, "idem"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "idem", "config.yml")
	for name, body := range map[string]string{
		"enforce": "scheduler: enforce\nheavy-lane: 3\n",
		"off":     "scheduler: off\nheavy-lane: 3\n",
		"observe": "scheduler: observe\nheavy-lane: 3\n",
	} {
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if width := machineLane(); width != 3 {
			t.Errorf("scheduler %s: lane %d, want 3", name, width)
		}
	}
	if err := os.WriteFile(cfg, []byte("heavy-lane: many\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if width := machineLane(); width != 1 {
		t.Errorf("a broken config gave lane %d, want the default (the worker's monitor says so and does the same)", width)
	}
}
