package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Lock and pid file names, inside the state directory.
const (
	LockFile = "hub.lock"
	PIDFile  = "hub.pid"
)

// HeldError says another hub holds the lock. PID is 0 when the holder's pid file cannot be read.
type HeldError struct{ PID int }

func (e *HeldError) Error() string {
	if e.PID == 0 {
		return "already running (pid unknown)"
	}
	return fmt.Sprintf("already running (pid %d)", e.PID)
}

// Lock is the single-instance lock. The kernel drops it when the process dies, so there is no stale-pid logic.
type Lock struct {
	f   *os.File
	pid string
}

// AcquireLock takes flock(LOCK_EX|LOCK_NB) on <dir>/hub.lock and writes this process's pid to <dir>/hub.pid. The pid
// is in a side file so a hub that loses the race can name the holder without touching the locked file. A hub that
// cannot get the lock gets a *HeldError.
//
// Known limit (left as is, it is cosmetic): a killed hub leaves hub.pid behind. A second hub that fails to lock in the
// instant between the next hub's lock and its pid write can name that stale pid in the message.
func AcquireLock(dir string) (*Lock, error) {
	f, err := os.OpenFile(filepath.Join(dir, LockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &HeldError{PID: readPID(dir)}
		}
		return nil, err
	}
	pidPath := filepath.Join(dir, PIDFile)
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{f: f, pid: pidPath}, nil
}

// Release drops the lock and removes the pid file.
func (l *Lock) Release() {
	_ = os.Remove(l.pid)
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}

func readPID(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, PIDFile))
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}
