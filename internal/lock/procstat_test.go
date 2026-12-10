package lock

import (
	"testing"
	"time"
)

// A real /proc/<pid>/stat line: the command name holds spaces and a parenthesis, and field 22 is the start time.
const statLine = "4242 (a (b) c) S 1 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 123456 1000000 200 18446744073709551615 1 1 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0\n"

func TestParseProcStat(t *testing.T) {
	state, ticks, ok := parseProcStat([]byte(statLine))
	if !ok || state != 'S' || ticks != 123456 {
		t.Fatalf("state %q ticks %d ok %v", state, ticks, ok)
	}
	zombie := "7 (true) Z 1 7 7 0 -1 4 0 0 0 0 0 0 0 0 20 0 1 0 99 0 0 0\n"
	if state, ticks, ok := parseProcStat([]byte(zombie)); !ok || state != 'Z' || ticks != 99 {
		t.Errorf("zombie: state %q ticks %d ok %v", state, ticks, ok)
	}
	for _, bad := range []string{"", "no parenthesis", "1 (x) S 1 2 3", "1 (x) S " + "1 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1 x 1\n"} {
		if _, _, ok := parseProcStat([]byte(bad)); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

// The start time is the boot time plus the ticks since boot, 100 to a second.
func TestStartFromTicks(t *testing.T) {
	boot := time.Unix(1_700_000_000, 0)
	for ticks, want := range map[uint64]time.Duration{0: 0, 100: time.Second, 123456: 1234*time.Second + 560*time.Millisecond, 1: 10 * time.Millisecond} {
		if got := startFromTicks(boot, ticks); !got.Equal(boot.Add(want)) {
			t.Errorf("%d ticks: %v, want boot+%v", ticks, got, want)
		}
	}
}

// The boot time is read once: a wall clock that steps forward afterwards (btime moves with it) does not move the start
// times computed from it, so a process is not taken for one that started after its lock.
func TestBootTimeIsReadOnce(t *testing.T) {
	reads := 0
	boot := time.Unix(1_700_000_000, 0)
	b := &bootClock{read: func() (time.Time, bool) { reads++; return boot, true }}
	first, ok := b.get()
	if !ok || !first.Equal(boot) {
		t.Fatalf("first read %v %v", first, ok)
	}
	boot = boot.Add(3 * time.Hour) // the wall clock stepped forward
	second, _ := b.get()
	if !second.Equal(first) || reads != 1 {
		t.Errorf("second read %v after %d reads: the boot time moved with the clock", second, reads)
	}
}

// A boot time that could not be read is tried again next time, not remembered as missing.
func TestBootTimeIsTriedAgainAfterAFailure(t *testing.T) {
	works := false
	b := &bootClock{read: func() (time.Time, bool) { return time.Unix(5, 0), works }}
	if _, ok := b.get(); ok {
		t.Fatal("a failed read reported success")
	}
	works = true
	if got, ok := b.get(); !ok || !got.Equal(time.Unix(5, 0)) {
		t.Errorf("after the read works: %v %v", got, ok)
	}
}

// The start time of a process is only as exact as the clocks it is read from; a Linux one is derived from the boot
// time, so it gets the wider margin.
func TestAProcessStartedWithinTheMarginIsNotAfter(t *testing.T) {
	old := startOf
	start := time.Now()
	startOf = func(int) (time.Time, bool) { return start, true }
	defer func() { startOf = old }()
	if after, known := StartedAfter(1, start.Add(-leaderMargin/2)); !known || after {
		t.Errorf("started half a margin after the record: after %v known %v", after, known)
	}
	if after, _ := StartedAfter(1, start.Add(-leaderMargin-time.Second)); !after {
		t.Error("started well after the record: not after")
	}
}
