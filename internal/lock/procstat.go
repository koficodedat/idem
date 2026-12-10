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

// parseUptime reads /proc/uptime: the seconds since boot, suspend included, as its first field.
func parseUptime(raw []byte) (time.Duration, bool) {
	f := strings.Fields(string(raw))
	if len(f) == 0 {
		return 0, false
	}
	s, err := strconv.ParseFloat(f[0], 64)
	if err != nil || s < 0 {
		return 0, false
	}
	return time.Duration(s * float64(time.Second)), true
}

// maxFrames bounds the boot times kept. A machine's wall clock does not step often; past the bound the oldest frame is
// forgotten, which can only make a record older than it look newer than its process, once.
const maxFrames = 8

// bootFrames turns ticks since boot into a wall-clock start time that survives the wall clock being stepped.
//
// The boot time a start is counted from is the wall clock minus the time since boot (/proc/uptime), so it is only as
// steady as the wall clock: after a step (NTP, a manual change) it differs, by the size of the step. A record's time
// (a lock's Since) is in the frame of the clock when it was written, before the step or after it, and which one is not
// known. So every boot time seen is kept as a frame, and a process's start is the EARLIEST it has in any frame: it
// started after a record only if it did by every clock the machine has had, and a live holder never looks reused
// because the clock moved, forward or back. A genuine reuse is still seen unless a step hid it, which only makes a
// stale lock last, never frees a live one.
type bootFrames struct {
	// read is the boot time now: the wall clock minus the time since boot. False: it cannot be read.
	read func() (time.Time, bool)

	mu     sync.Mutex
	frames []time.Time
}

// start is when a process that started ticks clock ticks after boot started, in the earliest frame. False when the boot
// time cannot be read.
func (b *bootFrames) start(ticks uint64) (time.Time, bool) {
	cur, ok := b.read()
	if !ok {
		return time.Time{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := false
	for _, f := range b.frames {
		if d := cur.Sub(f); d <= startMargin && d >= -startMargin {
			seen = true
			break
		}
	}
	if !seen {
		if len(b.frames) >= maxFrames {
			b.frames = b.frames[1:]
		}
		b.frames = append(b.frames, cur)
	}
	earliest := b.frames[0]
	for _, f := range b.frames[1:] {
		if f.Before(earliest) {
			earliest = f
		}
	}
	return startFromTicks(earliest, ticks), true
}
