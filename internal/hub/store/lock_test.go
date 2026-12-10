package store

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestSecondLockFailsAndNamesTheHolder(t *testing.T) {
	dir := t.TempDir()
	first, err := AcquireLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = AcquireLock(dir)
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("want HeldError, got %v", err)
	}
	if held.PID != os.Getpid() {
		t.Fatalf("holder pid %d, want %d", held.PID, os.Getpid())
	}
	if want := "already running (pid " + strconv.Itoa(os.Getpid()) + ")"; err.Error() != want {
		t.Fatalf("message %q, want %q", err.Error(), want)
	}
	first.Release()
	again, err := AcquireLock(dir)
	if err != nil {
		t.Fatalf("the lock must be free after Release: %v", err)
	}
	again.Release()
}

func TestHeldLockWithoutPIDFileStillFails(t *testing.T) {
	dir := t.TempDir()
	l, err := AcquireLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	_ = os.Remove(filepath.Join(dir, PIDFile))
	_, err = AcquireLock(dir)
	var held *HeldError
	if !errors.As(err, &held) || held.PID != 0 {
		t.Fatalf("want HeldError with pid 0, got %v", err)
	}
	if !strings.Contains(err.Error(), "already running") {
		t.Fatalf("message %q", err.Error())
	}
}

func TestLockFilesArePrivate(t *testing.T) {
	dir := t.TempDir()
	l, err := AcquireLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	for _, n := range []string{LockFile, PIDFile} {
		if m := mode(t, filepath.Join(dir, n)); m != 0o600 {
			t.Errorf("%s has mode %o", n, m)
		}
	}
}

func TestAcquireLockFailsInAMissingDir(t *testing.T) {
	if _, err := AcquireLock(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("want an error")
	}
}
