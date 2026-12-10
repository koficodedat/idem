package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmptyFileIsTheDefaults(t *testing.T) {
	for _, in := range []string{"", "# only a comment\n"} {
		c, err := Parse([]byte(in))
		if err != nil || c != Defaults() {
			t.Errorf("%q: got %+v, %v", in, c, err)
		}
	}
}

func TestDefaults(t *testing.T) {
	d := Defaults()
	if d.KeepRunning || d.Notify || d.Concurrency != 6 || d.Policy != "fifo" {
		t.Fatalf("defaults: %+v", d)
	}
}

func TestParseKnownKeys(t *testing.T) {
	c, err := Parse([]byte("keep-running: true\nnotify: true\nconcurrency: 3\npolicy: fifo\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.KeepRunning || !c.Notify || c.Concurrency != 3 || c.Policy != "fifo" {
		t.Fatalf("got %+v", c)
	}
}

// 0.4 ran on the defaults when it met a key it did not know (plan 9). The hub reports every unknown key by name.
func TestUnknownKeysAreReportedByName(t *testing.T) {
	_, err := Parse([]byte("keep-running: true\nconcurency: 3\nheavy: 1\n"))
	if err == nil {
		t.Fatal("unknown keys must be an error, not a silent default")
	}
	for _, want := range []string{"concurency", "heavy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

func TestBadValues(t *testing.T) {
	for name, in := range map[string]string{
		"concurrency zero":      "concurrency: 0",
		"concurrency too big":   "concurrency: 500",
		"concurrency text":      "concurrency: many",
		"keep-running text":     "keep-running: sometimes",
		"notify number":         "notify: 3",
		"policy unknown":        "policy: fair-share",
		"two documents":         "notify: true\n---\nnotify: false\n",
		"not a mapping":         "- a\n- b\n",
		"concurrency fractions": "concurrency: 2.5",
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestLoadMissingFileIsTheDefaults(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "hub.yml"))
	if err != nil || c != Defaults() {
		t.Fatalf("got %+v, %v", c, err)
	}
}

func TestLoadNamesTheFileInTheError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hub.yml")
	if err := os.WriteFile(p, []byte("bogus: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), p) {
		t.Fatalf("want an error naming %s, got %v", p, err)
	}
}

func TestPathFollowsTheUserConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	p, err := Path()
	if err != nil || p != "/cfg/idem/hub.yml" {
		t.Fatalf("got %q, %v", p, err)
	}
}

func TestSettings(t *testing.T) {
	s := Config{KeepRunning: true, Concurrency: 4, Policy: "fifo"}.Settings()
	if !s.KeepRunning || s.Cap != 4 {
		t.Fatalf("got %+v", s)
	}
}
