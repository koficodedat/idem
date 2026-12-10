package lock

import (
	"time"

	"golang.org/x/sys/unix"
)

// startKnown: procStart reads a live process's start time here, so an unknown one means the process is gone.
const startKnown = true

// startMargin is how far after a record a process may have started and still count as the one that wrote it. The kernel
// stores a Mac process's start time as it read the wall clock then, so only reading precision is left.
const startMargin = time.Second

// procStart is when process pid started, from the kernel's process table.
func procStart(pid int) (time.Time, bool) {
	if pid <= 0 {
		return time.Time{}, false
	}
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || k == nil || int(k.Proc.P_pid) != pid {
		return time.Time{}, false
	}
	tv := k.Proc.P_starttime
	if tv.Sec == 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(tv.Sec), int64(tv.Usec)*1000), true
}
