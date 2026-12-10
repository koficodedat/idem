package lock

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// startKnown: procStart reads a live process's start time here, so an unknown one means the process is gone.
const startKnown = true

// startMargin is how far after a record a process may have started and still count as the one that wrote it
// (StartedAfter). A Linux start time is derived (the boot time plus ticks since boot), and the boot time is only as
// steady as the wall clock it was read against: the first read is kept (bootClock), and this margin covers the wall
// clock's drift before it and the 1-second grain of btime, though not a step of minutes. Only a stale-lock judgment
// reads it: OwnsGroup, which decides whether to signal a group, keeps the tighter leaderMargin.
const startMargin = 5 * time.Second

var boot = &bootClock{read: bootTime}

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

// procStart is when process pid started: /proc/<pid>/stat field 22 (clock ticks after boot) plus the boot time.
func procStart(pid int) (time.Time, bool) {
	_, ticks, ok := readStat(pid)
	if !ok {
		return time.Time{}, false
	}
	b, ok := boot.get()
	if !ok {
		return time.Time{}, false
	}
	return startFromTicks(b, ticks), true
}

// isZombie reports whether process pid has exited and only waits for its parent: state Z in /proc/<pid>/stat.
func isZombie(pid int) bool {
	state, _, ok := readStat(pid)
	return ok && state == 'Z'
}

// zombieKnown: isZombie can tell here.
const zombieKnown = true

func bootTime() (time.Time, bool) {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return time.Time{}, false
			}
			return time.Unix(n, 0), true
		}
	}
	return time.Time{}, false
}
