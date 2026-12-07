package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/config"
)

func TestWeightCPUNote(t *testing.T) {
	none := &config.Config{Jobs: map[string]*config.Job{"a": {Name: "a"}}, JobOrder: []string{"a"}}
	if n := weightCPUNote(none); n != "" {
		t.Errorf("no weight: note %q", n)
	}
	memOnly := &config.Config{Jobs: map[string]*config.Job{"b": {Name: "b", Weight: &config.Weight{Mem: 1 << 30}}}, JobOrder: []string{"b"}}
	if n := weightCPUNote(memOnly); n != "" {
		t.Errorf("mem-only weight: note %q", n)
	}
	some := &config.Config{Jobs: map[string]*config.Job{"a": {Name: "a"}, "b": {Name: "b", Weight: &config.Weight{CPU: 4, Mem: 1 << 30}}}, JobOrder: []string{"a", "b"}}
	want := "job b sets weight.cpu, which idem 0.4 ignores; set heavy: true on a heavy job"
	if n := weightCPUNote(some); n != want {
		t.Errorf("note %q, want %q", n, want)
	}
	two := &config.Config{Jobs: map[string]*config.Job{"a": {Name: "a", Weight: &config.Weight{CPU: 2}}, "b": {Name: "b", Weight: &config.Weight{CPU: 4}}}, JobOrder: []string{"a", "b"}}
	want = "jobs a, b set weight.cpu, which idem 0.4 ignores; set heavy: true on a heavy job"
	if n := weightCPUNote(two); n != want {
		t.Errorf("note %q, want %q", n, want)
	}
}

// A note is neither a pass nor a problem: it has no check mark.
func TestDoctorPrintsANoteWithoutACheckMark(t *testing.T) {
	for _, c := range []struct {
		c    check
		want string
	}{
		{check{ok: true, what: "git"}, "  ✓ git\n"},
		{check{ok: true, note: true, what: "job b sets weight.cpu"}, "  note: job b sets weight.cpu\n"},
		{check{what: "git", problem: "missing", fix: "install it"}, "  ✗ git: missing\n      → install it\n"},
	} {
		if got := checkLine(c.c); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

// doctorWhats runs doctorChecks in a throwaway repo whose .idem.yml is jobs, and returns the checks' text.
func doctorWhats(t *testing.T, jobs string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(dir, config.FileName), []byte("version: 1\nimage: {ref: ghcr.io/o/r-ci}\njobs:\n"+jobs), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "c"}} {
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	a, err := app.Open(dir, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var sb strings.Builder
	for _, c := range doctorChecks(ctx, a, false, &cobra.Command{}) {
		sb.WriteString(c.what + "\n")
	}
	return sb.String()
}

func TestDoctorNotesWeightCPU(t *testing.T) {
	const note = "job a sets weight.cpu, which idem 0.4 ignores"
	if got := doctorWhats(t, "  a: {weight: {cpu: 4, mem: 1g}, steps: [{run: x}]}\n"); !strings.Contains(got, note) {
		t.Errorf("no note for weight.cpu:\n%s", got)
	}
	if got := doctorWhats(t, "  a: {weight: {mem: 1g}, steps: [{run: x}]}\n"); strings.Contains(got, note) {
		t.Errorf("note for a mem-only weight:\n%s", got)
	}
}
