package lock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// signals records every signal the lock package would send, and sends none but signal 0 (the existence check). A
// guard that failed would otherwise SIGTERM every process the user owns (pgid 1) or this test's own group.
type signals struct {
	mu   sync.Mutex
	sent []string
	// probe answers signal 0 for a group; nil asks the kernel.
	probe func(pgid int) error
}

func (s *signals) install(t *testing.T) {
	t.Helper()
	old := killFn
	killFn = func(pid int, sig syscall.Signal) error {
		if sig == 0 {
			if s.probe != nil && pid < 0 {
				return s.probe(-pid)
			}
			return syscall.Kill(pid, 0)
		}
		s.mu.Lock()
		s.sent = append(s.sent, strconv.Itoa(pid)+":"+sig.String())
		s.mu.Unlock()
		return nil
	}
	t.Cleanup(func() { killFn = old })
}

func (s *signals) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sent...)
}

// OwnsGroup says whether a recorded group is still the one idem recorded, and only then may it be signaled.
func TestOwnsGroup(t *testing.T) {
	recorded := time.Now()
	parent, _ := syscall.Getpgid(os.Getppid())
	for _, tc := range []struct {
		name     string
		pgid     int
		recorded time.Time
		probe    error     // the answer to kill(-pgid, 0)
		start    time.Time // the leader's start; zero: unknown (the leader has exited)
		want     bool
	}{
		{"no group", 0, recorded, nil, time.Time{}, false},
		{"pgid 1: kill(-1) signals every process the user owns", 1, recorded, nil, time.Time{}, false},
		{"negative", -5, recorded, nil, time.Time{}, false},
		{"this process's own group", syscall.Getpgrp(), recorded, nil, time.Time{}, false},
		{"this process's pid", os.Getpid(), recorded, nil, time.Time{}, false},
		{"the parent's group (the shell or git running idem)", parent, recorded, nil, time.Time{}, false},
		{"gone (ESRCH)", 4242, recorded, syscall.ESRCH, time.Time{}, false},
		{"another user's (EPERM): never ours", 4242, recorded, syscall.EPERM, time.Time{}, false},
		{"no recorded time (an older or edited record)", 4242, time.Time{}, nil, recorded.Add(-time.Minute), false},
		{"leader started before the record", 4242, recorded, nil, recorded.Add(-time.Minute), true},
		{"leader started within the margin", 4242, recorded, nil, recorded.Add(500 * time.Millisecond), true},
		{"leader started after the record: the number was reused", 4242, recorded, nil, recorded.Add(2 * time.Second), false},
		// Unknown start: the leader exited. It may be the holder's own leftovers, or a reused number whose new leader
		// exited (`cat log | less` with cat gone): never ours where the start time can be read.
		{"leader exited, members remain", 4242, recorded, nil, time.Time{}, !startKnown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sig := &signals{probe: func(int) error { return tc.probe }}
			sig.install(t)
			oldStart := startOf
			startOf = func(int) (time.Time, bool) { return tc.start, !tc.start.IsZero() }
			t.Cleanup(func() { startOf = oldStart })
			if got := OwnsGroup(tc.pgid, tc.recorded); got != tc.want {
				t.Errorf("OwnsGroup(%d) = %v, want %v", tc.pgid, got, tc.want)
			}
			if s := sig.list(); len(s) != 0 {
				t.Errorf("OwnsGroup sent %v", s)
			}
		})
	}
}

// ReapGroupCtx sends nothing to a group that is not the recorded one: pgid 1, this process's own group, another
// user's group. No real signal is sent here: a guard that failed would SIGTERM every process the user owns.
func TestReapGroupCtxNeverSignalsAGroupItDoesNotOwn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pgid  int
		probe error
	}{
		{"pgid 1", 1, nil},
		{"own group", syscall.Getpgrp(), nil},
		{"another user's group", 4242, syscall.EPERM},
		{"gone", 4242, syscall.ESRCH},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sig := &signals{probe: func(int) error { return tc.probe }}
			sig.install(t)
			ReapGroupCtx(context.Background(), tc.pgid, time.Now(), 10*time.Millisecond)
			if s := sig.list(); len(s) != 0 {
				t.Errorf("sent %v", s)
			}
		})
	}
	// Recorded before the leader started (a reused number): nothing either, on a real group that must survive.
	pg := sleepGroup(t)
	ReapGroupCtx(context.Background(), pg, time.Now().Add(-time.Minute), 10*time.Millisecond)
	if !groupLives(pg) {
		t.Error("stopped a group whose leader started after the record")
	}
}

// leaderGoneGroup starts a process group whose leader exits at once and leaves a member running: the shape of a
// user's `cat log | less` once cat has exited. It returns the group, already without its leader.
func leaderGoneGroup(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", "sleep 30 >/dev/null 2>&1 & exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pg := cmd.Process.Pid
	_ = cmd.Wait() // the leader has exited; the background sleep was forked before it did
	t.Cleanup(func() { _ = syscall.Kill(-pg, syscall.SIGKILL) })
	if !groupLives(pg) {
		t.Fatal("fixture: the group has no member left")
	}
	return pg
}

// A group number that came round again for a group created after the record, whose leader
// has exited, is not the holder's: OwnsGroup refuses it, a reap leaves it running, and a waiter for the lock takes
// the lock without stopping it.
func TestReusedGroupWithoutItsLeaderIsNotOwned(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	if !startKnown {
		t.Skip("no process start time on this platform")
	}
	recorded := time.Now().Add(-time.Minute)
	pg := leaderGoneGroup(t)
	if OwnsGroup(pg, recorded) {
		t.Error("OwnsGroup is true for a group created after the record")
	}
	ReapGroupCtx(context.Background(), pg, recorded, 10*time.Millisecond)
	dir := t.TempDir()
	writeHeavy(t, dir, pg, recorded)
	acquireWithin(t, dir, pidAlive)
	if !groupLives(pg) {
		t.Error("the user's group was stopped")
	}
}

// A holder's age counts from when its command's group was recorded, not from when it took
// the lock: `idem lock --heavy --timeout 5h59m` that waited 14 minutes for the lane is not over 6 hours old while its
// command runs.
func TestHolderAgesFromItsCommandsStart(t *testing.T) {
	now := time.Now()
	live := &Holder{PID: os.Getpid(), PGID: 4242, PGIDAt: now.Add(-5 * time.Hour), Heavy: true, Since: now.Add(-6*time.Hour - 10*time.Minute)}
	if why := StaleReason(live, now, pidAlive, 0); why != "" {
		t.Errorf("a live holder 5 h into its command is stale: %s", why)
	}
	dir := t.TempDir()
	writeHolder(t, dir, *live)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if release, err := Acquire(ctx, dir, "e2e", Holder{PID: os.Getpid(), RunID: "me"}, pidAlive, nil); err == nil {
		release()
		t.Fatal("took the lock of a live holder 5 h into its command")
	}
	old := *live
	old.PGIDAt = now.Add(-6*time.Hour - time.Minute)
	if why := StaleReason(&old, now, pidAlive, 0); why == "" {
		t.Error("a holder 6 h into its command is not stale")
	}
}

// ownGroupsEnv makes the test binary report OwnsGroup on its own group and its parent's group, then exit: the
// child is started in a group that is neither its parent's nor led by itself, so each guard is seen alone.
const ownGroupsEnv = "IDEM_LOCK_OWN_GROUPS"

func TestMain(m *testing.M) {
	if os.Getenv(ownGroupsEnv) != "" {
		parent, _ := syscall.Getpgid(os.Getppid())
		now := time.Now()
		fmt.Printf("own=%v parent=%v pgrp=%d pid=%d parentpgrp=%d\n",
			OwnsGroup(syscall.Getpgrp(), now), OwnsGroup(parent, now), syscall.Getpgrp(), os.Getpid(), parent)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// ownGroups runs the test binary in the group of a sleep it starts (so the child's group is not led by the child,
// and is not its parent's), and returns what the child said of its own group and its parent's.
func ownGroups(t *testing.T) (own, parent string) {
	t.Helper()
	host := sleepGroup(t)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), ownGroupsEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: host}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("child: %v", err)
	}
	f := strings.Fields(string(out))
	if len(f) != 5 || f[2] != "pgrp="+strconv.Itoa(host) || f[3] == "pid="+strconv.Itoa(host) || f[4] == "parentpgrp="+strconv.Itoa(host) {
		t.Fatalf("fixture: child said %q, want it in group %d, not leading it, its parent elsewhere", out, host)
	}
	return f[0], f[1]
}

// Against the real kernel, a process never owns its own group, though the group is alive, was
// led by a process that started before the record, and is not its parent's.
func TestOwnsGroupRefusesItsOwnGroup(t *testing.T) {
	if testing.Short() {
		t.Skip("starts processes")
	}
	if own, _ := ownGroups(t); own != "own=false" {
		t.Errorf("%s: the child owns its own group", own)
	}
}

// Against the real kernel, a process never owns its parent's group (the shell or git running
// idem), though it is alive and is not its own.
func TestOwnsGroupRefusesItsParentsGroup(t *testing.T) {
	if testing.Short() {
		t.Skip("starts processes")
	}
	if _, parent := ownGroups(t); parent != "parent=false" {
		t.Errorf("%s: the child owns its parent's group", parent)
	}
}

// The leader's start time is read from the kernel: a process started now started after a minute ago, and before an
// hour from now.
func TestProcStartReadsTheKernel(t *testing.T) {
	pg := sleepGroup(t)
	start, ok := procStart(pg)
	if !ok {
		t.Skip("no process start time on this platform")
	}
	if start.Before(time.Now().Add(-time.Minute)) || start.After(time.Now().Add(time.Second)) {
		t.Errorf("start %v", start)
	}
	if _, ok := procStart(1 << 30); ok {
		t.Error("a start time for a pid that does not exist")
	}
}

// writeHeavy writes a heavy holder whose idem is gone (pid 1<<30) and who recorded pgid at at.
func writeHeavy(t *testing.T, dir string, pgid int, at time.Time) {
	t.Helper()
	writeHolder(t, dir, Holder{PID: 1 << 30, PGID: pgid, PGIDAt: at, RunID: "gone", Heavy: true, Since: at})
}

func acquireWithin(t *testing.T, dir string, alive Alive) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := Acquire(ctx, dir, "e2e", Holder{PID: os.Getpid(), RunID: "me"}, alive, nil)
	if err != nil {
		t.Fatalf("the lock was not taken: %v", err)
	}
	release()
}

// A gone heavy holder whose group number now belongs to an unrelated group (its leader started after the
// record): the lock is free and that group survives.
func TestGoneHeavyHolderLeavesAReusedGroupAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	alive := func(h Holder) bool { return pidAlive(h) || (h.PGID > 0 && groupLives(h.PGID)) }
	dir := t.TempDir()
	recorded := time.Now().Add(-time.Minute)
	unrelated := sleepGroup(t)
	writeHeavy(t, dir, unrelated, recorded)
	acquireWithin(t, dir, alive)
	if !groupLives(unrelated) {
		t.Error("an unrelated group was stopped")
	}
}

// rootGroup finds a process group led by a root-owned process (not pid 1), which this test cannot signal (EPERM).
func rootGroup(t *testing.T) int {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("running as root: every group can be signaled")
	}
	out, err := exec.Command("ps", "-axo", "pid=,pgid=,uid=").Output()
	if err != nil {
		t.Skipf("ps: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != f[1] || f[2] != "0" || f[0] == "1" {
			continue
		}
		pg, _ := strconv.Atoi(f[0])
		if err := syscall.Kill(-pg, 0); errors.Is(err, syscall.EPERM) {
			return pg
		}
	}
	t.Skip("no root-owned process group")
	return 0
}

// A gone heavy holder whose group belongs to another user (every member EPERM) is not ours: the lock is
// freed, nothing is signaled, and the wait does not last forever.
func TestGoneHeavyHolderWithAnotherUsersGroupFreesTheLock(t *testing.T) {
	pg := rootGroup(t)
	alive := func(h Holder) bool { return pidAlive(h) || (h.PGID > 0 && groupAliveForTest(h.PGID)) }
	dir := t.TempDir()
	writeHeavy(t, dir, pg, time.Now())
	acquireWithin(t, dir, alive)
}

// groupAliveForTest is the holder rule's group check, EPERM included (as `idem lock` counts a group).
func groupAliveForTest(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// A heavy holder whose idem LIVES but has held the lock past PIDReuse is stale (its pid was probably reused), and
// its group is never stopped: a live pid may own it.
func TestOldHeavyHolderWithALivePidIsDroppedNotStopped(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	dir := t.TempDir()
	pg := sleepGroup(t)
	old := time.Now().Add(-7 * time.Hour)
	writeHolder(t, dir, Holder{PID: os.Getpid(), PGID: pg, PGIDAt: old, RunID: "old", Heavy: true, Since: old})
	acquireWithin(t, dir, pidAlive)
	if !groupLives(pg) {
		t.Error("stopped the group of a holder whose pid lives")
	}
}

// A reap whose context ends kills the group at once and returns, instead of waiting out the grace.
func TestReapGroupCtxReturnsWhenTheContextEnds(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	// The group ignores SIGTERM; it says so on stdout once the trap is set, so only SIGKILL can end it.
	cmd := exec.Command("sh", "-c", "trap '' TERM; echo ready; sleep 30 & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, 6)
	if _, err := io.ReadFull(out, ready); err != nil || string(ready) != "ready\n" {
		t.Fatalf("the group never set its trap: %q %v", ready, err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-exited })
	recorded := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	ReapGroupCtx(ctx, cmd.Process.Pid, recorded, 10*time.Second)
	took := time.Since(start)
	if took > 3*time.Second {
		t.Errorf("returned after %s, with the context ended at 200ms", took)
	}
	if took < 150*time.Millisecond {
		t.Errorf("returned after %s: the TERM-ignoring group ended before the context did", took)
	}
	<-exited // the TERM-ignoring leader was killed
}

// StartedAfter tells a reused pid from the process that wrote a record, by the process's start time, against the
// real kernel: a child started after a time is after it; one started before is not, within the margin.
func TestStartedAfter(t *testing.T) {
	before := time.Now().Add(-time.Minute)
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	after, known := StartedAfter(cmd.Process.Pid, before)
	if known != startKnown || (known && !after) {
		t.Errorf("a child started now, against a minute ago: after %v known %v", after, known)
	}
	if after, known := StartedAfter(cmd.Process.Pid, time.Now()); after || known != startKnown {
		t.Errorf("a child started just now, against now: after %v known %v", after, known)
	}
	if _, known := StartedAfter(0, before); known {
		t.Error("pid 0: a start time is known")
	}
}
