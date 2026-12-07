package userconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	want := Config{Scheduler: Observe, Ceiling: 85, Queue: 15 * time.Minute, HeavyLane: 1}
	if got := Defaults(); got != want {
		t.Errorf("Defaults() = %+v, want %+v", got, want)
	}
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		want       Config
	}{
		{"empty file is the defaults", "", Defaults()},
		{"comment only", "# nothing yet\n", Defaults()},
		{"scheduler only", "scheduler: enforce\n", Config{Scheduler: Enforce, Ceiling: 85, Queue: 15 * time.Minute, HeavyLane: 1}},
		{"off", "scheduler: off\n", Config{Scheduler: Off, Ceiling: 85, Queue: 15 * time.Minute, HeavyLane: 1}},
		{"all keys", "scheduler: observe\nceiling: 70\nqueue: 30m\n", Config{Scheduler: Observe, Ceiling: 70, Queue: 30 * time.Minute, HeavyLane: 1}},
		{"fractional ceiling and days", "ceiling: 92.5\nqueue: 1d\n", Config{Scheduler: Observe, Ceiling: 92.5, Queue: 24 * time.Hour, HeavyLane: 1}},
		{"ceiling bounds", "ceiling: 50\n", Config{Scheduler: Observe, Ceiling: 50, Queue: 15 * time.Minute, HeavyLane: 1}},
		{"ceiling at 100", "ceiling: 100\n", Config{Scheduler: Observe, Ceiling: 100, Queue: 15 * time.Minute, HeavyLane: 1}},
		{"heavy-lane 2", "heavy-lane: 2\n", Config{Scheduler: Observe, Ceiling: 85, Queue: 15 * time.Minute, HeavyLane: 2}},
		{"heavy-lane bounds", "heavy-lane: 8\n", Config{Scheduler: Observe, Ceiling: 85, Queue: 15 * time.Minute, HeavyLane: 8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"unknown key", "schedular: observe\n", "field schedular not found"},
		{"bad mode", "scheduler: maybe\n", `scheduler: "maybe" is not off, observe or enforce`},
		{"ceiling low", "ceiling: 49\n", "ceiling: 49 is not between 50 and 100"},
		{"ceiling high", "ceiling: 101\n", "ceiling: 101 is not between 50 and 100"},
		{"ceiling zero", "ceiling: 0\n", "ceiling: 0 is not between 50 and 100"},
		{"ceiling text", "ceiling: high\n", "ceiling"},
		{"heavy-lane zero", "heavy-lane: 0\n", "heavy-lane: 0 is not between 1 and 8; use 1 on a workstation"},
		{"heavy-lane nine", "heavy-lane: 9\n", "heavy-lane: 9 is not between 1 and 8"},
		{"heavy-lane text", "heavy-lane: many\n", "heavy-lane: \"many\" is not a whole number"},
		{"heavy-lane fraction", "heavy-lane: 1.5\n", "heavy-lane"},
		{"queue bad", "queue: forever\n", `queue: invalid duration "forever"`},
		{"queue zero", "queue: 0s\n", "queue: invalid duration"},
		{"second document", "scheduler: off\n---\nceiling: 60\n", "only one YAML document"},
		{"not a mapping", "- a\n- b\n", "cannot unmarshal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestLoadMissingFileIsDefaults(t *testing.T) {
	got, err := Load(filepath.Join(t.TempDir(), "nope", "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if got != Defaults() {
		t.Errorf("got %+v, want defaults", got)
	}
}

func TestLoadNamesTheFileInErrors(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(p, []byte("ceiling: 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), p) || !strings.Contains(err.Error(), "ceiling") {
		t.Fatalf("err = %v, want the path and the key", err)
	}
}

func TestLoadUnreadableFileIsAnError(t *testing.T) {
	dir := t.TempDir() // a directory where the file should be: not "missing", so not silently the defaults
	if _, err := Load(dir); err == nil {
		t.Fatal("Load of a directory succeeded")
	}
}

func TestPath(t *testing.T) {
	for _, tc := range []struct{ name, xdg, home, want string }{
		{"home", "", "/home/me", "/home/me/.config/idem/config.yml"},
		{"xdg", "/x/cfg", "/home/me", "/x/cfg/idem/config.yml"},
		{"relative xdg is ignored", "cfg", "/home/me", "/home/me/.config/idem/config.yml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pathFrom(tc.xdg, tc.home)
			if err != nil || got != tc.want {
				t.Errorf("pathFrom = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if _, err := pathFrom("", ""); err == nil {
		t.Error("pathFrom with no home succeeded")
	}
}

func TestQueueFor(t *testing.T) {
	c := Config{Queue: 15 * time.Minute}
	if got := c.QueueFor(0); got != 15*time.Minute {
		t.Errorf("QueueFor(0) = %v, want the user's 15m", got)
	}
	if got := c.QueueFor(40 * time.Minute); got != 40*time.Minute {
		t.Errorf("QueueFor(40m) = %v, want the repo's 40m", got)
	}
}
