package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/docker"
)

// A docker client that lists one container of a dead pid and one of this process, and logs each removal.
func listingDocker(t *testing.T) (*docker.CLI, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "removed")
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
ps) case "$2" in -q) ;; *) printf 'c-old\ttest\trun-old\t%d\nc-mine\ttest\trun-mine\t%d\n' ;; esac ;;
volume) case "$2" in ls) printf 'v-old\ttest\trun-old\t%d\n' ;; rm) echo "volume $4" >> %s ;; esac ;;
rm) echo "container $4" >> %s ;;
esac
`, 1<<30, os.Getpid(), 1<<30, log, log)
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &docker.CLI{Bin: bin, Host: "test"}, log
}

// At start the hub clears what its dead predecessor left, and only that.
func TestRecoverReapsTheDeadHubsObjects(t *testing.T) {
	d, log := listingDocker(t)
	n, err := New(Options{StateDir: t.TempDir(), Docker: d}).Recover(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("reaped %d: %v", n, err)
	}
	b, _ := os.ReadFile(log)
	if got := string(b); !strings.Contains(got, "container c-old") || !strings.Contains(got, "volume v-old") || strings.Contains(got, "c-mine") {
		t.Errorf("removed:\n%s", got)
	}
}
