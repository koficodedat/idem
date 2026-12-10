package lock

import (
	"bytes"
	"strconv"
	"strings"
	"sync"
	"time"
)

// clockTicks is USER_HZ, the unit of /proc/<pid>/stat's start time: 100 on every Linux idem runs on.
const clockTicks = 100

// parseProcStat reads the fields of a /proc/<pid>/stat line that idem needs: the process state (field 3) and its start
// time in clock ticks after boot (field 22). The command name (field 2) may hold spaces and parentheses, so the fields
// that follow are read from after the last ')'.
func parseProcStat(raw []byte) (state byte, startTicks uint64, ok bool) {
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return 0, 0, false
	}
	f := strings.Fields(string(raw[i+1:])) // f[0] is field 3
	if len(f) < 20 || f[0] == "" {
		return 0, 0, false
	}
	ticks, err := strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return f[0][0], ticks, true
}

// startFromTicks is when a process that started ticks clock ticks after boot started, given the boot time.
func startFromTicks(boot time.Time, ticks uint64) time.Time {
	return boot.Add(time.Duration(ticks) * time.Second / clockTicks)
}

// bootClock is the machine's boot time, read once. /proc/stat's btime is the wall clock minus the time since boot, so
// it moves when the wall clock steps (NTP, a resume from sleep); every start time computed from a later read would move
// with it, and a live holder would look like a process that started after its lock. Read once, a step after the first
// read changes nothing here.
type bootClock struct {
	read func() (time.Time, bool)

	mu sync.Mutex
	t  time.Time
	ok bool
}

// get is the boot time as first read. A read that failed is not remembered: the next call tries again.
func (b *bootClock) get() (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.ok {
		b.t, b.ok = b.read()
	}
	return b.t, b.ok
}
