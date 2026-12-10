package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
	"github.com/koficodedat/idem/internal/hub/paths"
)

// withHub points the CLI at a hub in this process and keeps the machine's own scheduler files in scratch directories.
func withHub(t *testing.T, o hubrig.Options) *hubrig.Hub {
	t.Helper()
	h := hubrig.Start(t, o)
	t.Setenv(paths.EnvStateDir, h.Dir)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // no user config: observe
	return h
}

func untilTrue(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// `idem lock --heavy` holds a heavy lease at the hub while its command runs, and the lease is gone after.
func TestLockHoldsAHubLeaseWhileTheCommandRuns(t *testing.T) {
	h := withHub(t, hubrig.Options{Fair: true})
	flag := filepath.Join(t.TempDir(), "go")
	done := make(chan int, 1)
	var out, errOut bytes.Buffer
	go func() {
		done <- Execute([]string{"lock", "e2e", "--heavy", "--", "sh", "-c", `while [ ! -f "$0" ]; do sleep 0.02; done`, flag}, &out, &errOut)
	}()
	untilTrue(t, "the lease at the hub", 5*time.Second, func() bool { return len(h.Engine.Leases().Leases) == 1 })
	l := h.Engine.Leases().Leases[0]
	if l.Class != api.LeaseHeavy || l.Command != "lock e2e" || l.State != api.LeaseGranted || l.PID != os.Getpid() || l.Version == "" {
		t.Errorf("lease %+v", l)
	}
	if strings.Contains(l.Command, flag) || strings.Contains(l.Command, "sleep") {
		t.Errorf("the command's arguments reached the hub: %q", l.Command)
	}
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	untilTrue(t, "the lease to be freed", time.Second, func() bool { return len(h.Engine.Leases().Leases) == 0 })
	if errOut.Len() != 0 {
		t.Errorf("stderr %q: a hub that works says nothing", errOut.String())
	}
}

// Two heavy commands through one hub run one after the other, even in observe, which on its own never makes a command wait.
func TestTwoHeavyLocksSerializeThroughTheHub(t *testing.T) {
	withHub(t, hubrig.Options{Fair: true})
	log := filepath.Join(t.TempDir(), "log")
	script := `echo "start $1" >> "$0"; sleep 0.25; echo "end $1" >> "$0"`
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out, errOut bytes.Buffer
			if code := Execute([]string{"lock", name, "--heavy", "--", "sh", "-c", script, log, name}, &out, &errOut); code != 0 {
				t.Errorf("lock %s: exit %d: %s", name, code, errOut.String())
			}
		}()
	}
	wg.Wait()
	b, _ := os.ReadFile(log)
	lines := strings.Fields(strings.ReplaceAll(string(b), "\n", " "))
	if len(lines) != 8 || lines[0] != "start" || lines[2] != "end" || lines[0+4] != "start" || lines[6] != "end" || lines[1] != lines[3] || lines[5] != lines[7] || lines[1] == lines[5] {
		t.Errorf("the two commands overlapped or did not both run: %q", strings.TrimSpace(string(b)))
	}
}

func TestLightLockIsRecordedAtTheHubButNeverWaits(t *testing.T) {
	h := withHub(t, hubrig.Options{Fair: true})
	flag := filepath.Join(t.TempDir(), "go")
	done := make(chan int, 1)
	var out, errOut bytes.Buffer
	go func() {
		done <- Execute([]string{"lock", "docs", "--", "sh", "-c", `while [ ! -f "$0" ]; do sleep 0.02; done`, flag}, &out, &errOut)
	}()
	untilTrue(t, "the lease at the hub", 5*time.Second, func() bool { return len(h.Engine.Leases().Leases) == 1 })
	if l := h.Engine.Leases().Leases[0]; l.Class != api.LeaseLight || l.State != api.LeaseGranted {
		t.Errorf("lease %+v", l)
	}
	_ = os.WriteFile(flag, nil, 0o644)
	if code := <-done; code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
}

// With no hub, `idem lock` is what it was: the same exit code and output, nothing said about a hub.
func TestLockWithoutAHubSaysNothingAboutOne(t *testing.T) {
	t.Setenv(paths.EnvStateDir, t.TempDir()) // a state directory with no socket
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "e2e", "--heavy", "--", "sh", "-c", "echo inside; exit 7"}, &out, &errOut); code != 7 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if out.String() != "inside\n" || errOut.Len() != 0 {
		t.Errorf("stdout %q, stderr %q", out.String(), errOut.String())
	}
}

// A hub that is down at the moment of the call (a socket file with nothing behind it) is the same: file store, no words.
func TestLockWithAStaleHubSocketUsesTheFileStore(t *testing.T) {
	h := withHub(t, hubrig.Options{Fair: true})
	h.Stop() // the socket file is removed; leave a stale one in its place
	sock := paths.Socket(h.Dir)
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "e2e", "--heavy", "--", "true"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr %q", errOut.String())
	}
}

// The exclusive file lock is still taken, so a sync run or an old idem on the same machine stays excluded.
func TestLockStillTakesTheFileLockWithAHub(t *testing.T) {
	withHub(t, hubrig.Options{Fair: true})
	flag := filepath.Join(t.TempDir(), "go")
	done := make(chan int, 1)
	var out, errOut bytes.Buffer
	go func() {
		done <- Execute([]string{"lock", "e2e", "--heavy", "--", "sh", "-c", `while [ ! -f "$0" ]; do sleep 0.02; done`, flag}, &out, &errOut)
	}()
	untilTrue(t, "the lock file", 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(LockDir(), "e2e.lock"))
		return err == nil
	})
	_ = os.WriteFile(flag, nil, 0o644)
	<-done
}
