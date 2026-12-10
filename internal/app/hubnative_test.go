package app

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
)

// lockedOut is a process's output that a test can read while the process still writes.
type lockedOut struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedOut) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedOut) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// `idem run --native` asks the hub for a lease for each job. These tests run the real binary against a hub in this
// process; the state directory is scratch, so no real hub is ever asked.

func (e *env) nativeConfig(jobs string) {
	e.t.Helper()
	cfg := "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: " + fakeDigest + "\n  platforms: {linux/arm64: " + fakeDigest + "}\njobs:\n" + jobs
	if err := os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(cfg), 0o644); err != nil {
		e.t.Fatal(err)
	}
	e.mustGit("add", ".idem.yml")
	e.mustGit("commit", "-q", "-m", "native jobs")
}

// startNative starts `idem run --native` and returns a function that waits for its exit code and output.
func (e *env) startNative(stateDir string) func() (int, string) {
	e.t.Helper()
	cfgDir := filepath.Join(filepath.Dir(e.work), "config")
	_ = os.MkdirAll(filepath.Join(cfgDir, "idem"), 0o755)
	cmd := exec.Command(idemBin, "run", "--native")
	cmd.Dir, cmd.Env = e.work, append(os.Environ(), append(e.vars, "XDG_CONFIG_HOME="+cfgDir, "IDEM_STATE_DIR="+stateDir)...)
	var out lockedOut
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		code := 0
		if err := cmd.Wait(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = -1
			}
		}
		done <- code
	}()
	e.t.Cleanup(func() { _ = cmd.Process.Kill() })
	return func() (int, string) {
		select {
		case c := <-done:
			return c, out.String()
		case <-time.After(60 * time.Second):
			e.t.Fatal("idem run --native did not finish")
		}
		return 0, ""
	}
}

func awaitLeases(t *testing.T, h *hubrig.Hub, want int) []api.Lease {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ls := h.Engine.Leases().Leases; len(ls) == want {
			return ls
		}
	}
	t.Fatalf("hub holds %d leases, want %d", len(h.Engine.Leases().Leases), want)
	return nil
}

func TestNativeRunHoldsAHubLeasePerJob(t *testing.T) {
	e := setupEnv(t, nil, true)
	h := hubrig.Start(t, hubrig.Options{Fair: true})
	flag := filepath.Join(t.TempDir(), "go")
	e.nativeConfig("  a:\n    heavy: true\n    steps: [{run: 'while [ ! -f " + flag + " ]; do sleep 0.05; done'}]\n")
	wait := e.startNative(h.Dir)
	ls := awaitLeases(t, h, 1)
	if ls[0].Class != api.LeaseHeavy || ls[0].Command != "run --native a" || ls[0].State != api.LeaseGranted || ls[0].Version == "" {
		t.Errorf("lease %+v", ls[0])
	}
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := wait(); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	awaitLeases(t, h, 0)
}

// Two native runs with a heavy job each take the hub's heavy lane one after the other.
func TestTwoNativeRunsSerializeOnTheHeavyLane(t *testing.T) {
	e := setupEnv(t, nil, true)
	h := hubrig.Start(t, hubrig.Options{Fair: true})
	flag := filepath.Join(t.TempDir(), "go")
	e.nativeConfig("  a:\n    heavy: true\n    steps: [{run: 'while [ ! -f " + flag + " ]; do sleep 0.05; done'}]\n")
	first := e.startNative(h.Dir)
	awaitLeases(t, h, 1)
	second := e.startNative(h.Dir)
	var ls []api.Lease
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ls = h.Engine.Leases().Leases; len(ls) == 2 {
			break
		}
	}
	if len(ls) != 2 || ls[0].State != api.LeaseGranted || ls[1].State != api.LeaseQueued {
		t.Fatalf("want one granted and one queued lease, got %+v", ls)
	}
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for i, wait := range []func() (int, string){first, second} {
		if code, out := wait(); code != 0 {
			t.Fatalf("run %d: exit %d:\n%s", i, code, out)
		}
	}
	awaitLeases(t, h, 0)
}
