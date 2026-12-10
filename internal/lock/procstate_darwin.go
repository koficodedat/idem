package lock

import "golang.org/x/sys/unix"

// zombieKnown: isZombie can tell here.
const zombieKnown = true

// szomb is the BSD process state of a process that has exited and waits to be collected (SZOMB in <sys/proc.h>).
const szomb = 5

// isZombie reports whether process pid has exited and is only waiting for its parent, from the kernel's process table.
// A process that cannot be read is not a zombie as far as this says: kill(pid, 0) already told it is there.
func isZombie(pid int) bool {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || k == nil || int(k.Proc.P_pid) != pid {
		return false
	}
	return k.Proc.P_stat == szomb
}
