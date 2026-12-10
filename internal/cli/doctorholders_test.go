package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sched"
)

// noDocker is a docker client that cannot answer: a holder is judged by its pid alone.
var noDocker = &docker.CLI{Bin: "/nonexistent/docker", Host: "h"}

// A live holder keeps its lock however long it holds it, so doctor names the ones that have held for over 12 hours.
func TestDoctorNamesALockHeldOver12Hours(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := LockDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string, since time.Time) {
		b, _ := json.Marshal(lock.Holder{PID: os.Getpid(), RunID: "r-" + name, Repo: "alpha", Job: name, Nonce: "n-" + name, Since: since})
		if err := os.WriteFile(lock.Path(dir, name), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	write("e2e", now.Add(-13*time.Hour))
	write("unit", now.Add(-time.Hour))
	got := stuckHolderNotes(now, noDocker)
	if len(got) != 1 || !strings.Contains(got[0], "e2e") || !strings.Contains(got[0], "over 12h") || strings.Contains(got[0], "unit") {
		t.Fatalf("notes %q", got)
	}
}

func TestDoctorSaysNothingWhenNothingIsHeld(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if got := stuckHolderNotes(time.Now(), noDocker); len(got) != 0 {
		t.Errorf("notes %q", got)
	}
}

// A waiter and a lease in the scheduler's directory (<state>/sched, where every run and `idem load` keep them) that
// have held for 13 hours are named. Doctor reads that directory, not the state directory above it.
func TestDoctorSeesStuckSchedHolders(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	st := sched.Store{Dir: filepath.Join(app.StateDir(), "sched")}
	who := lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "alpha", Job: "e2e", Sha: "3f1c2ab"}
	if _, err := st.TicketFor(context.Background(), who, sched.InVM, sched.Light, 1<<30); err != nil {
		t.Fatal(err)
	}
	h, err := st.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "r2", Repo: "beta", Job: "unit", Sha: "3f1c2ab"}, sched.InVM, sched.Light, 1<<30, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	got := strings.Join(stuckHolderNotes(time.Now().Add(13*time.Hour), noDocker), "\n")
	for _, want := range []string{"over 12h", "alpha e2e", "beta unit"} {
		if !strings.Contains(got, want) {
			t.Errorf("notes lack %q:\n%s", want, got)
		}
	}
	if none := stuckHolderNotes(time.Now().Add(time.Hour), noDocker); len(none) != 0 {
		t.Errorf("an hour in, notes %q", none)
	}
}

// Doctor only looks: a lease whose holder is gone stays where it is for the run that cleans up.
func TestDoctorRemovesNothing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := filepath.Join(app.StateDir(), "sched", "leases")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gone := time.Now().Add(-13 * time.Hour)
	raw, _ := json.Marshal(map[string]any{
		"Lease":  sched.Lease{ID: "gone", Repo: "alpha", Job: "e2e", Admitted: gone},
		"Holder": lock.Holder{PID: 1 << 30, RunID: "", Repo: "alpha", Job: "e2e", Since: gone},
		"Beat":   gone,
	})
	path := filepath.Join(dir, "gone.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = stuckHolderNotes(time.Now(), noDocker)
	if _, err := os.Stat(path); err != nil {
		t.Errorf("doctor removed a lease file: %v", err)
	}
}
