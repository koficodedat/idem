package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/lock"
)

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
	got := stuckHolderNotes(now)
	if len(got) != 1 || !strings.Contains(got[0], "e2e") || !strings.Contains(got[0], "over 12h") || strings.Contains(got[0], "unit") {
		t.Fatalf("notes %q", got)
	}
}

func TestDoctorSaysNothingWhenNothingIsHeld(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if got := stuckHolderNotes(time.Now()); len(got) != 0 {
		t.Errorf("notes %q", got)
	}
}
