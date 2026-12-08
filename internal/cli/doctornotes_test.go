package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
)

func heavyTrue() *bool { v := true; return &v }

func jobsCfg(minimum string, jobs ...*config.Job) *config.Config {
	c := &config.Config{Idem: minimum, Jobs: map[string]*config.Job{}}
	for _, j := range jobs {
		c.Jobs[j.Name] = j
		c.JobOrder = append(c.JobOrder, j.Name)
	}
	return c
}

// heavy: and hang: need idem 0.4.0. A binary that reads them accepts a stale minimum, so doctor says so.
func TestMinimumNote(t *testing.T) {
	heavy := &config.Job{Name: "e2e", Heavy: heavyTrue()}
	hang := &config.Job{Name: "slow", Hang: 5 * time.Minute}
	hangOff := &config.Job{Name: "quiet", Hang: config.HangOff}
	plain := &config.Job{Name: "lint"}
	for _, c := range []struct {
		name string
		cfg  *config.Config
		want string // substring of the note, "" for no note
	}{
		{"no new keys", jobsCfg("0.3.2", plain), ""},
		{"heavy with 0.4.0", jobsCfg("0.4.0", heavy), ""},
		{"heavy with newer", jobsCfg("0.5.0", heavy), ""},
		{"heavy with 0.3.2", jobsCfg("0.3.2", heavy), "job e2e sets heavy:, which needs idem: 0.4.0 or newer; .idem.yml says 0.3.2: raise idem: to 0.4.0"},
		{"heavy without a minimum", jobsCfg("", heavy), "job e2e sets heavy:, which needs idem: 0.4.0 or newer; .idem.yml has no idem: line: raise idem: to 0.4.0"},
		{"hang with 0.3.2", jobsCfg("0.3.2", hang), "job slow sets hang:, which needs idem: 0.4.0"},
		{"hang off with 0.3.2", jobsCfg("0.3.2", hangOff), "job quiet sets hang:"},
		{"both", jobsCfg("0.3.2", heavy, hang), "jobs e2e, slow set heavy: and hang:, which need idem: 0.4.0 or newer; .idem.yml says 0.3.2: raise idem: to 0.4.0"},
	} {
		got := minimumNote(c.cfg)
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: note %q, want it to contain %q", c.name, got, c.want)
		}
	}
}

func TestWorkflowPinNotes(t *testing.T) {
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(wf, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sha := strings.Repeat("a", 40)
	write("old.yml", "jobs:\n  v:\n    steps:\n      - uses: koficodedat/idem/verify@"+sha+" # v0.3.2\n")
	write("new.yml", "jobs:\n  v:\n    steps:\n      - uses: koficodedat/idem/setup@"+sha+" # v0.4.0\n")
	write("nocomment.yml", "jobs:\n  v:\n    steps:\n      - uses: koficodedat/idem/setup@"+sha+"\n")
	write("other.yml", "jobs:\n  v:\n    steps:\n      - uses: actions/checkout@"+sha+" # v4.0.0\n")
	got := workflowPinNotes(dir, "0.4.0")
	if len(got) != 1 || !strings.Contains(got[0], "old.yml") || !strings.Contains(got[0], "v0.3.2") || !strings.Contains(got[0], "0.4.0") {
		t.Fatalf("notes %q, want one about old.yml", got)
	}
	if got := workflowPinNotes(dir, "0.3.2"); len(got) != 0 {
		t.Errorf("pin at the minimum: notes %q", got)
	}
	if got := workflowPinNotes(dir, ""); len(got) != 0 {
		t.Errorf("no minimum: notes %q", got)
	}
	if got := workflowPinNotes(t.TempDir(), "0.4.0"); len(got) != 0 {
		t.Errorf("no workflows: notes %q", got)
	}
}
