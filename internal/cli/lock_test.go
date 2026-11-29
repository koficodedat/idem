package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestLockRunsCommandAndForwardsExitCode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"lock", "e2e", "--", "sh", "-c", "echo inside; exit 7"}, &out, &errOut); code != 7 {
		t.Fatalf("exit %d, want 7 (stderr %q)", code, errOut.String())
	}
	if out.String() != "inside\n" {
		t.Errorf("stdout %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(LockDir(), "e2e.lock")); !os.IsNotExist(err) {
		t.Error("lock not released after the command")
	}
	if code := Execute([]string{"lock", "e2e", "true"}, &out, &errOut); code != ExitUsage {
		t.Errorf("missing --: exit %d", code)
	}
}
