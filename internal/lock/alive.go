package lock

import (
	"errors"
	"syscall"
)

// PIDAlive reports whether pid is a process that can still hold something: it exists (EPERM means it exists and is
// not ours) and it is not a zombie. A zombie has exited and only waits for its parent to collect it, which a stuck or
// absent parent may never do; kill(pid, 0) still succeeds for it, so a lock, lease or ticket that named it would stay
// held forever. A process that is only stopped (SIGSTOP) is alive: that is the owner's to resolve.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	return !isZombie(pid)
}
