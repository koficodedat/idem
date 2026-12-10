package lock

import (
	"os"
	"strconv"
	"time"
)

// startKnown: procStart reads a live process's start time here, so an unknown one means the process is gone.
const startKnown = true

// startMargin is how far after a record a process may have started and still count as the one that wrote it
// (StartedAfter). A Linux start time is derived (the boot time plus ticks since boot), and the boot time is the wall
// clock minus the uptime, read twice a few microseconds apart: this margin covers that and the clocks' drift, and
// bootFrames covers a step of the wall clock. Only a stale-lock judgment reads it: OwnsGroup, which decides whether to
// signal a group, keeps the tighter leaderMargin.
const startMargin = 5 * time.Second

var boot = &bootFrames{read: bootNow}

func readStat(pid int) (state byte, ticks uint64, ok bool) {
	if pid <= 0 {
		return 0, 0, false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, false
	}
	return parseProcStat(raw)
}

// procStart is when process pid started: /proc/<pid>/stat field 22 (clock ticks after boot) plus the boot time, in the
// earliest frame of the wall clock (bootFrames).
func procStart(pid int) (time.Time, bool) {
	_, ticks, ok := readStat(pid)
	if !ok {
		return time.Time{}, false
	}
	return boot.start(ticks)
}

// isZombie reports whether process pid has exited and only waits for its parent: state Z in /proc/<pid>/stat.
func isZombie(pid int) bool {
	state, _, ok := readStat(pid)
	return ok && state == 'Z'
}

// zombieKnown: isZombie can tell here.
const zombieKnown = true

// bootNow is the boot time by the wall clock now: the wall clock minus /proc/uptime. The uptime counts from boot on the
// boot-time clock, which no step of the wall clock moves.
func bootNow() (time.Time, bool) {
	raw, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return time.Time{}, false
	}
	up, ok := parseUptime(raw)
	if !ok {
		return time.Time{}, false
	}
	return time.Now().Add(-up), true
}
