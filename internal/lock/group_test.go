package lock

import (
	"context"
	"errors"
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

// I2: OwnsGroup says whether a recorded group is still the one idem recorded, and only then may it be signalled.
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
		{"leader exited, members remain", 4242, recorded, nil, time.Time{}, true},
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

// I2: ReapGroupCtx sends nothing to a group that is not the recorded one: pgid 1, this process's own group, another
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

// I2 (a): a gone heavy holder whose group number now belongs to an unrelated group (its leader started after the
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
		t.Skip("running as root: every group can be signalled")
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

// I2 (d): a gone heavy holder whose group belongs to another user (every member EPERM) is not ours: the lock is
// freed, nothing is signalled, and the wait does not last forever.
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

// I1: a heavy holder whose idem LIVES but has held the lock past PIDReuse is stale (its pid was probably reused), and
// its group is never stopped: a live pid may own it.
func TestOldHeavyHolderWithALivePidIsDroppedNotStopped(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	dir := t.TempDir()
	pg := sleepGroup(t)
	old := time.Now().Add(-7 * time.Hour)
	writeHolder(t, dir, Holder{PID: os.Getpid(), PGID: pg, PGIDAt: time.Now(), RunID: "old", Heavy: true, Since: old})
	acquireWithin(t, dir, pidAlive)
	if !groupLives(pg) {
		t.Error("stopped the group of a holder whose pid lives")
	}
}

// M3: a reap whose context ends kills the group at once and returns, instead of waiting out the grace.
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
