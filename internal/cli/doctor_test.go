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
	"github.com/koficodedat/idem/internal/userconfig"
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
	var sb strings.Builder
	for _, c := range doctorRepo(t, jobs, nil) {
		sb.WriteString(c.what + "\n")
	}
	return sb.String()
}

// doctorRepo runs doctorChecks in a throwaway repo (and an empty global git config); setup may change the repo first.
func doctorRepo(t *testing.T, jobs string, setup func(dir string)) []check {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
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
	if setup != nil {
		setup(dir)
	}
	a, err := app.Open(dir, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return doctorChecks(ctx, a, false, &cobra.Command{})
}

// `scheduler: off` does not switch the measurements off for runs that go through the hub: the hub queues on them in
// every mode. So the check that the metrics directory can be written must not be skipped, and its fix must not
// send the user to the setting that does not help.
func TestDoctorChecksTheMetricsDirEvenWhenTheSchedulerIsOff(t *testing.T) {
	checks := doctorRepo(t, "  a:\n    run: \"true\"\n", func(string) {
		cfg, err := userconfig.Path()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte("scheduler: off\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		metrics := filepath.Join(app.StateDir(), "metrics")
		if err := os.MkdirAll(filepath.Dir(metrics), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(metrics, []byte("not a directory"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	var got check
	for _, c := range checks {
		if strings.Contains(c.what, "machine scheduler") {
			got = c
		}
	}
	if got.what == "" {
		t.Fatal("no machine scheduler check")
	}
	if got.ok {
		t.Errorf("a metrics directory that cannot be written passed under `scheduler: off`: %+v", got)
	}
	if strings.Contains(got.fix, "scheduler: off") {
		t.Errorf("the fix %q sends the user to the setting that does not help", got.fix)
	}
}

// hooksCheck is the doctor's check about git hooks.
func hooksCheck(t *testing.T, checks []check) check {
	t.Helper()
	for _, c := range checks {
		if strings.Contains(c.what, "git hooks") {
			return c
		}
	}
	t.Fatal("no git hooks check")
	return check{}
}

func TestDoctorFailsWhenHooksPathIsGone(t *testing.T) {
	checks := doctorRepo(t, "  a: {steps: [{run: x}]}\n", func(dir string) {
		c := exec.Command("git", "config", "core.hooksPath", "/nonexistent/old-checkout/.githooks")
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	})
	c := hooksCheck(t, checks)
	if c.ok || !strings.Contains(c.problem, "does not exist") || !strings.Contains(c.fix, "idem init") {
		t.Errorf("hooks check for a missing directory: %+v", c)
	}
}

func TestDoctorPassesInstalledHooks(t *testing.T) {
	checks := doctorRepo(t, "  a: {steps: [{run: x}]}\n", func(dir string) {
		a, err := app.Open(dir, os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.InstallHooks(".githooks", false); err != nil {
			t.Fatal(err)
		}
	})
	if c := hooksCheck(t, checks); !c.ok {
		t.Errorf("hooks check after install: %+v", c)
	}
	for _, c := range checks {
		if c.note && strings.Contains(c.what, "reference-transaction") {
			t.Errorf("note about reference-transaction after install: %+v", c)
		}
	}
}

// A hooks directory with only a pre-push (a shared one, say) passes, with a note that no status is posted after a push.
func TestDoctorNotesAMissingReferenceTransactionHook(t *testing.T) {
	checks := doctorRepo(t, "  a: {steps: [{run: x}]}\n", func(dir string) {
		hooks := filepath.Join(dir, "shared")
		if err := os.MkdirAll(hooks, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte(app.HookScripts["pre-push"]), 0o755); err != nil {
			t.Fatal(err)
		}
		c := exec.Command("git", "config", "core.hooksPath", hooks)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	})
	if c := hooksCheck(t, checks); !c.ok {
		t.Errorf("hooks check with only a pre-push: %+v", c)
	}
	found := false
	for _, c := range checks {
		found = found || (c.note && strings.Contains(c.what, "reference-transaction"))
	}
	if !found {
		t.Error("no note about the missing reference-transaction hook")
	}
}

func TestDoctorNotesAStaleMinimumForHeavy(t *testing.T) {
	const note = "job a sets heavy:, which needs idem: 0.4.0 or newer"
	if got := doctorWhats(t, "  a: {heavy: true, steps: [{run: x}]}\n"); !strings.Contains(got, note) {
		t.Errorf("no note for heavy: without an idem: line:\n%s", got)
	}
	if got := doctorWhats(t, "  a: {steps: [{run: x}]}\n"); strings.Contains(got, "heavy:") {
		t.Errorf("note without heavy: or hang:\n%s", got)
	}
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
