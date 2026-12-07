package lock

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"time"
)

// startKnown: procStart reads a live process's start time here, so an unknown one means the process is gone.
const startKnown = true

// clockTicks is USER_HZ, the unit of /proc/<pid>/stat's start time: 100 on every Linux idem runs on.
const clockTicks = 100

// procStart is when process pid started: /proc/<pid>/stat field 22 (clock ticks after boot) plus the boot time
// (btime in /proc/stat).
func procStart(pid int) (time.Time, bool) {
	if pid <= 0 {
		return time.Time{}, false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return time.Time{}, false
	}
	// The command name (field 2) may hold spaces and parentheses: the fields that follow start after the last ')'.
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return time.Time{}, false
	}
	f := strings.Fields(string(raw[i+1:])) // f[0] is field 3
	if len(f) < 20 {
		return time.Time{}, false
	}
	ticks, err := strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	boot, ok := bootTime()
	if !ok {
		return time.Time{}, false
	}
	return boot.Add(time.Duration(ticks) * time.Second / clockTicks), true
}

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
