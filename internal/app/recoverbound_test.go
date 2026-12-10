package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sched"
)

// hangingDocker is a docker client that hangs, as one does when the daemon wedges. Its listings for the reap (`ps -a`,
// `volume ls`) answer at once with nothing, so the time a test sees is the lease checks'; every other command hangs.
func hangingDocker(t *testing.T) *docker.CLI {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\ncase \"$*\" in *' -a '*|volume*) exit 0;; esac\nexec sleep 60\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &docker.CLI{Bin: bin, Host: "h"}
}

// deadHolder is a lock holder whose process is gone and that names a run, so asking whether it is alive means asking
// Docker whether the run's containers still run.
func deadHolder(t *testing.T, run string) lock.Holder {
	t.Helper()
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return lock.Holder{PID: c.Process.Pid, RunID: run, Repo: "alpha", Job: "j", Sha: "abc"}
}

// RecoverState keeps to the bound its caller gives it: with Docker hung, three leases of a dead hub cost the bound once,
// not 10 s each. The hub's watchdog trips at 60 s without progress, so a recovery that outruns its limit restart-loops it.
func TestRecoverStateKeepsToItsBoundWithAHungDocker(t *testing.T) {
	state := t.TempDir()
	st := sched.Store{Dir: filepath.Join(state, "sched")}
	for _, run := range []string{"R1", "R2", "R3"} {
		if _, err := st.RegisterLane(deadHolder(t, run), sched.InVM, sched.Light, 1<<30, 0); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, err := RecoverState(ctx, hangingDocker(t), state)
	took := time.Since(start)
	if took > 3*time.Second {
		t.Errorf("RecoverState took %v past a 1 s bound (err %v)", took.Round(100*time.Millisecond), err)
	}
	// A lease whose holder Docker could not be asked about is kept: its containers may be running. (A store read
	// without Docker's word on it is the one that would drop them, so look at the files.)
	if n := leaseFiles(t, state); n != 3 {
		t.Errorf("%d lease files left, want the 3 that could not be judged", n)
	}
}

func leaseFiles(t *testing.T, state string) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(state, "sched", "leases", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return len(files)
}

// The ctx also bounds the lease check of a single call: holderAliveCtx gives up with the ctx, and says "alive".
func TestHolderAliveStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	alive := holderAliveCtx(ctx, hangingDocker(t))(deadHolder(t, "R1"))
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the check ran %v past a 300 ms context", took)
	}
	if !alive {
		t.Error("a holder Docker could not be asked about was called gone")
	}
}
