package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	if d.KeepRunning || d.Notify || d.Concurrency != 6 || d.Policy != "fair" || d.KeepDays != 14 || d.Aging != 30*time.Minute {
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

// min-free-gib is the free space under which the hub stops starting runs (design 4.10). It may be a fraction.
func TestMinFreeGiB(t *testing.T) {
	d := Defaults()
	if d.MinFreeGiB != 2 || d.MinFree() != 2<<30 {
		t.Fatalf("default: %v GiB, %d bytes; want 2 GiB", d.MinFreeGiB, d.MinFree())
	}
	for in, want := range map[string]uint64{"min-free-gib: 5": 5 << 30, "min-free-gib: 0.5": 1 << 29, "min-free-gib: 4096": 4096 << 30} {
		c, err := Parse([]byte(in))
		if err != nil || c.MinFree() != want {
			t.Errorf("%q: %d bytes, %v; want %d", in, c.MinFree(), err, want)
		}
	}
	for name, in := range map[string]string{
		"zero": "min-free-gib: 0", "negative": "min-free-gib: -1", "too big": "min-free-gib: 5000",
		"text": "min-free-gib: lots", "bool": "min-free-gib: true",
		// Not a number, endless, or a figure so small that the hub could never see the disk run out before a write fails.
		"nan": "min-free-gib: .nan", "inf": "min-free-gib: .inf", "minus inf": "min-free-gib: -.inf",
		"tiny": "min-free-gib: 1e-12", "under the floor": "min-free-gib: 0.49", "a hundredth": "min-free-gib: 0.01",
	} {
		_, err := Parse([]byte(in))
		if err == nil || !strings.Contains(err.Error(), "min-free-gib") {
			t.Errorf("%s: err %v, want one that names the key", name, err)
		}
	}
}

func TestPageAndCommentKeys(t *testing.T) {
	d := Defaults()
	if !d.Page || d.PagePort != 7717 || d.PRComment {
		t.Fatalf("defaults: page %v on port %d, pr-comment %v; want the page on at 7717 and no comment", d.Page, d.PagePort, d.PRComment)
	}
	c, err := Parse([]byte("page: false\npage-port: 8123\npr-comment: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Page || c.PagePort != 8123 || !c.PRComment {
		t.Fatalf("got %+v", c)
	}
	if c, err = Parse([]byte("page-port: 7800\n")); err != nil || !c.Page || c.PagePort != 7800 {
		t.Fatalf("a port alone leaves the page on: %+v, %v", c, err)
	}
	if Defaults().PageToken {
		t.Error("the page token is on by default")
	}
	if c, err = Parse([]byte("page-token: true\n")); err != nil || !c.PageToken || !c.Page {
		t.Fatalf("page-token: %+v, %v", c, err)
	}
	if _, err = Parse([]byte("page-token: 1\n")); err == nil {
		t.Error("page-token: 1 was accepted")
	}
	for name, in := range map[string]string{
		"page text":         "page: yes please",
		"port zero":         "page-port: 0",
		"port privileged":   "page-port: 80",
		"port too big":      "page-port: 70000",
		"port text":         "page-port: seven",
		"port fraction":     "page-port: 7717.5",
		"pr-comment number": "pr-comment: 1",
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

// hub.yml is read by the launchd agent, which has no XDG variables, so it must not follow them.
func TestPathIgnoresXDGAndFollowsTheOverride(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	t.Setenv("IDEM_CONFIG_DIR", "/over")
	if p, err := Path(); err != nil || p != "/over/hub.yml" {
		t.Fatalf("with the override: %q, %v", p, err)
	}
	t.Setenv("IDEM_CONFIG_DIR", "")
	home, _ := os.UserHomeDir()
	if p, err := Path(); err != nil || p != filepath.Join(home, ".config", "idem", "hub.yml") {
		t.Fatalf("without it: %q, %v", p, err)
	}
}

func TestKeepDays(t *testing.T) {
	if d := Defaults().KeepDays; d != 14 {
		t.Errorf("default %d, want 14", d)
	}
	c, err := Parse([]byte("keep-days: 30\n"))
	if err != nil || c.KeepDays != 30 {
		t.Fatalf("got %+v, %v", c, err)
	}
	for _, bad := range []string{"keep-days: 0", "keep-days: -1", "keep-days: 99999", "keep-days: forever"} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestSettings(t *testing.T) {
	s := Config{KeepRunning: true, Concurrency: 4, Policy: "fifo"}.Settings()
	if !s.KeepRunning || s.Cap != 4 || s.Fair {
		t.Fatalf("got %+v", s)
	}
	s = Config{Concurrency: 4, Policy: "fair", Aging: 45 * time.Minute}.Settings()
	if !s.Fair || s.Aging != 45*time.Minute {
		t.Fatalf("got %+v", s)
	}
}

// The default is the fair order; fifo is the slice 1 order and the way back.
func TestPolicyKey(t *testing.T) {
	if s := Defaults().Settings(); !s.Fair {
		t.Errorf("the default policy is not fair: %+v", s)
	}
	for in, want := range map[string]bool{"policy: fair": true, "policy: fifo": false} {
		c, err := Parse([]byte(in))
		if err != nil || c.Settings().Fair != want {
			t.Errorf("%q: %+v %v", in, c, err)
		}
	}
	if _, err := Parse([]byte("policy: lifo")); err == nil || !strings.Contains(err.Error(), "fair") || !strings.Contains(err.Error(), "fifo") {
		t.Errorf("an unknown policy must name the two that exist: %v", err)
	}
}

func TestAgingKey(t *testing.T) {
	c, err := Parse([]byte("aging: 45m\n"))
	if err != nil || c.Aging != 45*time.Minute {
		t.Fatalf("got %+v, %v", c, err)
	}
	c, err = Parse([]byte("aging: 1h30m\n"))
	if err != nil || c.Aging != 90*time.Minute {
		t.Fatalf("got %+v, %v", c, err)
	}
	for _, bad := range []string{"aging: 0", "aging: 0s", "aging: -5m", "aging: soon", "aging: 30", "aging: 1000h", "aging: 10s"} {
		if _, err := Parse([]byte(bad)); err == nil || !strings.Contains(err.Error(), "aging") {
			t.Errorf("%q: want an error that names the key, got %v", bad, err)
		}
	}
}
