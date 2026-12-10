package lock

import (
	"runtime"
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

func TestParseUptime(t *testing.T) {
	d, ok := parseUptime([]byte("12345.67 98765.43\n"))
	if !ok || d != 12345*time.Second+670*time.Millisecond {
		t.Errorf("uptime %v %v", d, ok)
	}
	for _, bad := range []string{"", "x 1", "-5 1", "\n"} {
		if _, ok := parseUptime([]byte(bad)); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

// The boot time is the wall clock minus the time since boot, so it moves when the wall clock steps. Each boot time seen
// is kept as a frame, and a process's start is the earliest it has in any frame: a record written before a step is in
// the old frame, one written after it in the new, and neither may make a live holder look newer than its record.
func TestBootTimeFollowsTheWallClockWithoutMovingEarlierStarts(t *testing.T) {
	boot := time.Unix(1_700_000_000, 0)
	reads := 0
	b := &bootFrames{read: func() (time.Time, bool) { reads++; return boot, true }}
	const ticks = 123456 // 1234.56 s after boot
	first, ok := b.start(ticks)
	if !ok || !first.Equal(boot.Add(1234*time.Second+560*time.Millisecond)) {
		t.Fatalf("first start %v %v", first, ok)
	}
	// Wall-clock jitter inside the margin changes nothing and adds no frame.
	boot = boot.Add(startMargin / 2)
	if got, _ := b.start(ticks); !got.Equal(first) || len(b.frames) != 1 {
		t.Errorf("jitter: start %v, %d frames", got, len(b.frames))
	}
	boot = time.Unix(1_700_000_000, 0)
	// The wall clock steps FORWARD 3 h: the boot time derived now is 3 h later. A record written before the step
	// (its time in the old frame) must not read as older than the process: the earlier frame still counts.
	boot = boot.Add(3 * time.Hour)
	got, _ := b.start(ticks)
	if !got.Equal(first) {
		t.Errorf("after a forward step a start moved to %v, want it still %v (records written before the step)", got, first)
	}
	if len(b.frames) != 2 {
		t.Errorf("%d frames after one step, want 2", len(b.frames))
	}
	// A step BACK of 5 h from there: records written after it are in a frame 5 h before the one before.
	boot = boot.Add(-5 * time.Hour)
	got, _ = b.start(ticks)
	want := time.Unix(1_700_000_000, 0).Add(-2*time.Hour + 1234*time.Second + 560*time.Millisecond)
	if !got.Equal(want) {
		t.Errorf("after a step back the start is %v, want %v: the earliest frame decides", got, want)
	}
	// Stepping back to a boot time already seen adds no frame.
	boot = time.Unix(1_700_000_000, 0)
	b.start(ticks)
	if len(b.frames) != 3 {
		t.Errorf("%d frames after a return to a seen boot time, want 3", len(b.frames))
	}
}

// A process is judged to have started after a record only when it did in every frame the clock has had: a holder whose
// record is in either frame of a stepped clock is never taken for a reused pid.
func TestAStepOfTheWallClockNeverMakesALiveHolderLookReused(t *testing.T) {
	boot0 := time.Unix(1_700_000_000, 0)
	for name, step := range map[string]time.Duration{"forward 3h": 3 * time.Hour, "back 3h": -3 * time.Hour} {
		boot := boot0
		b := &bootFrames{read: func() (time.Time, bool) { return boot, true }}
		const ticks = 360000 // started 1 h after boot
		b.start(ticks)
		boot = boot0.Add(step) // the clock steps; a later read sees the new frame
		start, _ := b.start(ticks)
		// The holder took its lock 10 minutes after it started, by the clock of the frame it was in: before the step in
		// the old frame, or after it in the new one.
		for frame, since := range map[string]time.Time{
			"old frame": boot0.Add(time.Hour + 10*time.Minute),
			"new frame": boot0.Add(step).Add(time.Hour + 10*time.Minute),
		} {
			if start.After(since.Add(startMargin)) {
				t.Errorf("%s, record in the %s: the process looks started after its record (start %v, record %v)", name, frame, start, since)
			}
		}
	}
}

// A boot time that cannot be read says so; nothing is remembered from a failed read.
func TestBootTimeFailsOpen(t *testing.T) {
	works := false
	b := &bootFrames{read: func() (time.Time, bool) { return time.Unix(5, 0), works }}
	if _, ok := b.start(1); ok || len(b.frames) != 0 {
		t.Fatal("a failed read reported success")
	}
	works = true
	if got, ok := b.start(100); !ok || !got.Equal(time.Unix(6, 0)) {
		t.Errorf("after the read works: %v %v", got, ok)
	}
}

// The margin is part of what the checks mean: a process that started exactly the margin after a record is still the
// record's own, one millisecond later is not. A Linux start time is derived from the boot time, so its margin is wider.
func TestAProcessStartedWithinTheMarginIsNotAfter(t *testing.T) {
	want := time.Second
	if runtime.GOOS == "linux" {
		want = 5 * time.Second
	}
	if startMargin != want {
		t.Fatalf("startMargin is %v on %s, want %v: a change of the margin needs this test and its comment changed", startMargin, runtime.GOOS, want)
	}
	old := startOf
	defer func() { startOf = old }()
	at := time.Now()
	for name, c := range map[string]struct {
		start time.Time
		after bool
	}{
		"just inside":  {at.Add(want - time.Millisecond), false},
		"exactly":      {at.Add(want), false},
		"just outside": {at.Add(want + time.Millisecond), true},
		"before":       {at.Add(-time.Hour), false},
	} {
		startOf = func(int) (time.Time, bool) { return c.start, true }
		if after, known := StartedAfter(1, at); !known || after != c.after {
			t.Errorf("%s: after %v known %v, want after %v", name, after, known, c.after)
		}
	}
}
