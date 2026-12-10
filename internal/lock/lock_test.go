package lock

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Ported from beta scripts/local-ci/lock.test.ts.

func pidAlive(h Holder) bool { return h.PID == os.Getpid() || h.PID == 1 }

// AcquireEvery retries at its own interval: the scheduler's admit lock is held for a few file reads, so its waiters
// retry every 50 ms instead of every second (a wait for admission counts against limits.run, design §4.8.5).
func TestAcquireEveryRetriesAtItsInterval(t *testing.T) {
	dir := t.TempDir()
	rel, err := Acquire(context.Background(), dir, "admit", Holder{PID: os.Getpid(), RunID: "a"}, pidAlive, nil)
	if err != nil {
		t.Fatal(err)
	}
	tried := make(chan struct{})
	var once sync.Once
	type got struct {
		at  time.Time
		err error
	}
	done := make(chan got, 1)
	go func() {
		rel2, err := AcquireEvery(context.Background(), dir, "admit", Holder{PID: os.Getpid(), RunID: "b"}, pidAlive,
			func(string) { once.Do(func() { close(tried) }) }, 20*time.Millisecond)
		done <- got{time.Now(), err}
		if rel2 != nil {
			rel2()
		}
	}()
	<-tried // the waiter found the lock held and now sleeps its interval
	released := time.Now()
	rel()
	g := <-done
	if g.err != nil {
		t.Fatal(g.err)
	}
	if d := g.at.Sub(released); d > 500*time.Millisecond {
		t.Errorf("took the lock %s after it was released, want about 20 ms", d)
	}
}

// Design §4.8.5: a job still waiting for a lock when the run ends names who holds it, as "beta e2e @ 3f1c2ab".
func TestHeldNamesTheHolder(t *testing.T) {
	dir := t.TempDir()
	if h := Held(dir, "e2e"); h != nil {
		t.Errorf("no lock: %+v", h)
	}
	rel, err := Acquire(context.Background(), dir, "e2e", Holder{PID: os.Getpid(), RunID: "R", Repo: "beta", Job: "e2e", Sha: "3f1c2ab9d0"}, pidAlive, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	h := Held(dir, "e2e")
	if h == nil || h.Name() != "beta e2e @ 3f1c2ab" {
		t.Errorf("holder %+v", h)
	}
	for want, h := range map[string]Holder{"another run": {}, "gamma": {Repo: "gamma"}, "gamma @ deadbee": {Repo: "gamma", Sha: "deadbeef"}} {
		if got := h.Name(); got != want {
			t.Errorf("%+v: %q, want %q", h, got, want)
		}
	}
}

func TestStaleReason(t *testing.T) {
	now := time.Now()
	live := &Holder{PID: os.Getpid(), Since: now.Add(-time.Minute)}
	if r := StaleReason(live, now, pidAlive, time.Hour); r != "" {
		t.Errorf("live recent holder judged stale: %s", r)
	}
	gone := &Holder{PID: 1 << 30, Since: now}
	if r := StaleReason(gone, now, pidAlive, time.Hour); !strings.Contains(r, "exited") {
		t.Errorf("dead pid: %q", r)
	}
	slow := &Holder{PID: os.Getpid(), Since: now.Add(-3 * time.Hour)}
	if r := StaleReason(slow, now, pidAlive, time.Hour); r != "" {
		t.Errorf("slow live holder judged stale: liveness is the pid, not a time limit: %s", r)
	}
	ancient := &Holder{PID: os.Getpid(), Since: now.Add(-7 * time.Hour)}
	if r := StaleReason(ancient, now, pidAlive, time.Hour); !strings.Contains(r, "6 hours") {
		t.Errorf("pid-reuse fallback: %q", r)
	}
	if r := StaleReason(nil, now, pidAlive, time.Second); r != "" {
		t.Errorf("young unreadable lock judged stale: %s", r)
	}
	if r := StaleReason(nil, now, pidAlive, time.Minute); r == "" {
		t.Error("old unreadable lock judged live")
	}
	containersRunning := func(h Holder) bool { return h.RunID == "r-with-containers" }
	orphaned := &Holder{PID: 1 << 30, RunID: "r-with-containers", Since: now}
	if r := StaleReason(orphaned, now, containersRunning, time.Hour); r != "" {
		t.Errorf("holder with running containers judged stale: %s", r)
	}
}

func TestCreateAndRemoveStale(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "e2e.lock")
	if ok, err := create(file, []byte("first\n")); !ok || err != nil {
		t.Fatalf("create: %v %v", ok, err)
	}
	if ok, _ := create(file, []byte("second\n")); ok {
		t.Fatal("second create succeeded")
	}
	if b, _ := os.ReadFile(file); string(b) != "first\n" {
		t.Fatalf("lock content %q", b)
	}
	st, _ := os.Stat(file)
	if removeStale(file, inode(st), []byte("something else")) {
		t.Fatal("removed a lock that no longer holds what was judged")
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("a lock that didn't match was touched")
	}
	if !removeStale(file, inode(st), []byte("first\n")) {
		t.Fatal("did not remove the judged stale lock")
	}
	if removeStale(file, inode(st), []byte("first\n")) {
		t.Fatal("removeStale of a missing lock returned true")
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, "*.new.*"))
	if len(leftovers) != 0 {
		t.Errorf("aside files left: %v", leftovers)
	}
}

func TestAcquireFreeAndRelease(t *testing.T) {
	dir := t.TempDir()
	release, err := Acquire(context.Background(), dir, "e2e", Holder{PID: os.Getpid(), RunID: "r1", Repo: "beta", Sha: "abc1234def"}, pidAlive, nil)
	if err != nil {
		t.Fatal(err)
	}
	var h Holder
	b, _ := os.ReadFile(Path(dir, "e2e"))
	if json.Unmarshal(b, &h) != nil || h.PID != os.Getpid() || h.RunID != "r1" {
		t.Fatalf("holder %s", b)
	}
	release()
	if _, err := os.Stat(Path(dir, "e2e")); !os.IsNotExist(err) {
		t.Fatal("release left the lock")
	}
}

func writeHolder(t *testing.T, dir string, h Holder) {
	t.Helper()
	b, _ := json.Marshal(h)
	if err := os.WriteFile(Path(dir, "e2e"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAcquireReplacesStaleLock(t *testing.T) {
	dir := t.TempDir()
	writeHolder(t, dir, Holder{PID: 1 << 30, RunID: "dead", Since: time.Now()})
	var notes []string
	release, err := Acquire(context.Background(), dir, "e2e", Holder{PID: os.Getpid(), RunID: "r2"}, pidAlive, func(s string) { notes = append(notes, s) })
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if len(notes) == 0 || !strings.Contains(notes[0], "removed a stale e2e lock") {
		t.Errorf("notes %v", notes)
	}
}

// sleepGroup starts `sleep 30` as the leader of its own process group, killed with the test.
func sleepGroup(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-exited })
	return cmd.Process.Pid
}

func groupLives(pgid int) bool { return syscall.Kill(-pgid, 0) == nil }

// Design §4.8.7: an `idem lock --heavy` holder whose idem is gone is stale whatever its process group does: the
// command's timeout died with idem. The next waiter for the lock stops the group, then takes the lock. A plain
// holder's lock is held while its group lives, as before.
func TestHeavyHolderGoneStopsItsGroup(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	old := groupGrace
	groupGrace = 100 * time.Millisecond
	t.Cleanup(func() { groupGrace = old })
	// The holder rule `idem lock` uses: its pid, or a member of its command's process group.
	alive := func(h Holder) bool { return pidAlive(h) || (h.PGID > 0 && groupLives(h.PGID)) }

	plain := t.TempDir()
	pg := sleepGroup(t)
	writeHolder(t, plain, Holder{PID: 1 << 30, PGID: pg, RunID: "gone", Since: time.Now()})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if release, err := Acquire(ctx, plain, "e2e", Holder{PID: os.Getpid(), RunID: "me"}, alive, nil); err == nil {
		release()
		t.Fatal("took a plain lock whose command still runs")
	}
	if !groupLives(pg) {
		t.Error("stopped a plain holder's group")
	}

	heavy := t.TempDir()
	hg := sleepGroup(t)
	writeHolder(t, heavy, Holder{PID: 1 << 30, PGID: hg, PGIDAt: time.Now(), RunID: "gone", Heavy: true, Since: time.Now()})
	var notes []string
	hctx, hcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer hcancel()
	release, err := Acquire(hctx, heavy, "e2e", Holder{PID: os.Getpid(), RunID: "me"}, alive, func(s string) { notes = append(notes, s) })
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if groupLives(hg) {
		t.Error("the heavy holder's group still runs")
	}
	if len(notes) == 0 || !strings.Contains(notes[0], "removed a stale e2e lock (pid 1073741824 has exited; its command's process group was stopped)") {
		t.Errorf("notes %q", notes)
	}
}

// A heavy holder whose idem lives keeps its lock.
func TestHeavyHolderAliveKeepsItsLock(t *testing.T) {
	dir := t.TempDir()
	writeHolder(t, dir, Holder{PID: os.Getpid(), PGID: 1 << 30, RunID: "other", Heavy: true, Since: time.Now()})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if release, err := Acquire(ctx, dir, "e2e", Holder{PID: os.Getpid(), RunID: "me"}, pidAlive, nil); err == nil {
		release()
		t.Fatal("took a lock whose heavy holder lives")
	}
}

// A holder with no commit (`idem lock`) is named without " @ ".
func TestWaitNoteSkipsAnEmptySha(t *testing.T) {
	dir := t.TempDir()
	writeHolder(t, dir, Holder{PID: 1, RunID: "other", Repo: "alpha", Since: time.Now()})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var notes []string
	if release, err := Acquire(ctx, dir, "e2e", Holder{PID: os.Getpid(), RunID: "me"}, pidAlive, func(s string) { notes = append(notes, s) }); err == nil {
		release()
		t.Fatal("took a held lock")
	}
	if len(notes) == 0 || !strings.HasPrefix(notes[0], "waiting for e2e (alpha, pid 1, ") {
		t.Errorf("notes %q", notes)
	}
}

func TestAcquireWaitsForLiveHolder(t *testing.T) {
	dir := t.TempDir()
	writeHolder(t, dir, Holder{PID: 1, RunID: "other", Repo: "alpha", Sha: "1234567890", Since: time.Now()})
	var mu sync.Mutex
	var notes []string
	go func() {
		time.Sleep(1500 * time.Millisecond)
		os.Remove(Path(dir, "e2e"))
	}()
	start := time.Now()
	release, err := Acquire(context.Background(), dir, "e2e", Holder{PID: os.Getpid(), RunID: "me"}, pidAlive, func(s string) {
		mu.Lock()
		notes = append(notes, s)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if time.Since(start) < time.Second {
		t.Error("took the lock while it was held")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notes) < 2 || !strings.Contains(notes[0], "waiting for e2e (alpha @ 1234567") || !strings.Contains(notes[len(notes)-1], "lock taken after") {
		t.Errorf("notes %v", notes)
	}
}

func TestAcquireCancelledLeavesHolderAlone(t *testing.T) {
	dir := t.TempDir()
	writeHolder(t, dir, Holder{PID: 1, RunID: "other", Since: time.Now()})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := Acquire(ctx, dir, "e2e", Holder{PID: os.Getpid()}, pidAlive, nil); err == nil {
		t.Fatal("acquired a held lock")
	}
	var h Holder
	b, _ := os.ReadFile(Path(dir, "e2e"))
	if json.Unmarshal(b, &h) != nil || h.RunID != "other" {
		t.Fatalf("holder's lock changed: %s", b)
	}
}

func TestUnwritableDirFailsAtOnce(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0o500)
	defer os.Chmod(dir, 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := Acquire(ctx, dir, "e2e", Holder{PID: os.Getpid()}, pidAlive, nil); err == nil {
		t.Fatal("acquired in a read-only dir")
	}
	if time.Since(start) > time.Second {
		t.Error("spun instead of failing at once")
	}
}

func TestReleaseNeverRemovesAnotherHolder(t *testing.T) {
	dir := t.TempDir()
	release, err := Acquire(context.Background(), dir, "e2e", Holder{PID: os.Getpid(), RunID: "mine"}, pidAlive, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeHolder(t, dir, Holder{PID: 1, RunID: "theirs", Since: time.Now()})
	release()
	if _, err := os.Stat(Path(dir, "e2e")); err != nil {
		t.Fatal("release removed another holder's lock")
	}
}

func TestConcurrentWaitersOneHolderAtATime(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	inside, maxInside := 0, 0
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := Acquire(context.Background(), dir, "e2e", Holder{PID: os.Getpid(), RunID: string(rune('a' + i))}, pidAlive, nil)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			inside++
			maxInside = max(maxInside, inside)
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			inside--
			mu.Unlock()
			release()
		}()
	}
	wg.Wait()
	if maxInside != 1 {
		t.Errorf("%d holders at once", maxInside)
	}
}

func TestReleaseTwiceKeepsTheNextHolder(t *testing.T) {
	dir := t.TempDir()
	me := Holder{PID: os.Getpid(), RunID: "same-run"}
	release, err := Acquire(context.Background(), dir, "e2e", me, pidAlive, nil)
	if err != nil {
		t.Fatal(err)
	}
	release()
	// Another job of the same run (same pid and run id) takes it next.
	release2, err := Acquire(context.Background(), dir, "e2e", me, pidAlive, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
	release() // a second call of the first release must not remove the second holder's lock
	if _, err := os.Stat(Path(dir, "e2e")); err != nil {
		t.Fatal("a repeated release removed the next holder's lock")
	}
}

func TestLockNameValidated(t *testing.T) {
	for _, bad := range []string{"../x", "E2E", "", "a/b"} {
		if _, err := Acquire(context.Background(), t.TempDir(), bad, Holder{PID: os.Getpid()}, pidAlive, nil); err == nil {
			t.Errorf("lock name %q accepted", bad)
		}
	}
}

func TestSetPGID(t *testing.T) {
	dir := t.TempDir()
	release, _ := Acquire(context.Background(), dir, "e2e", Holder{PID: os.Getpid(), RunID: "r"}, pidAlive, nil)
	defer release()
	if err := SetPGID(dir, "e2e", 4242); err != nil {
		t.Fatal(err)
	}
	var h Holder
	b, _ := os.ReadFile(Path(dir, "e2e"))
	json.Unmarshal(b, &h)
	if h.PGID != 4242 || h.Nonce == "" {
		t.Errorf("holder %+v", h)
	}
}

func TestCancelledBeforeFirstAttempt(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Acquire(ctx, dir, "e2e", Holder{PID: os.Getpid()}, pidAlive, nil); err == nil {
		t.Fatal("acquired a free lock with a cancelled context")
	}
	if _, err := os.Stat(Path(dir, "e2e")); !os.IsNotExist(err) {
		t.Error("lock file created despite cancellation")
	}
}

func TestRemoveStaleNeverRemovesANewerHolder(t *testing.T) {
	dir := t.TempDir()
	file := Path(dir, "e2e")
	create(file, []byte("dead\n"))
	st, _ := os.Stat(file)
	os.Remove(file)                // the dead holder's lock went away...
	create(file, []byte("live\n")) // ...and a live holder took the name
	if removeStale(file, inode(st), []byte("dead\n")) {
		t.Fatal("removed the live holder's lock")
	}
	if b, _ := os.ReadFile(file); string(b) != "live\n" {
		t.Fatalf("lock now %q", b)
	}
}

// A live holder that took the lock more than 6 hours ago is still the holder when its process started before it
// took it: a hub run that waited overnight, or one long job. Only a process that started after the lock was taken is a
// reused pid. Where start times cannot be read the 6-hour rule still applies.
func TestStaleReasonOldLiveHolderStartedBeforeItIsLive(t *testing.T) {
	if _, known := StartedAfter(os.Getpid(), time.Now()); !known {
		t.Skip("process start times cannot be read here")
	}
	now := time.Now()
	held := &Holder{PID: os.Getpid(), Since: now.Add(24 * time.Hour)} // taken a day from now: this process is older
	later := now.Add(24*time.Hour + PIDReuse + time.Minute)           // and 6h1m have passed since
	if r := StaleReason(held, later, pidAlive, time.Hour); r != "" {
		t.Errorf("a live holder older than its lock judged stale: %s", r)
	}
	command := &Holder{PID: os.Getpid(), Since: now.Add(24 * time.Hour), PGIDAt: now.Add(24*time.Hour + time.Minute)}
	if r := StaleReason(command, later, pidAlive, time.Hour); r != "" {
		t.Errorf("a live `idem lock` holder older than its command judged stale: %s", r)
	}
	reused := &Holder{PID: os.Getpid(), Since: now.Add(-7 * time.Hour)} // this process started after the lock was taken
	if r := StaleReason(reused, now, pidAlive, time.Hour); !strings.Contains(r, "reused") {
		t.Errorf("a pid that started after the lock was taken: %q", r)
	}
}

// Where a start time cannot be read the 6-hour rule bounds a live holder, as before.
func TestStaleReasonFallsBackToSixHoursWithoutAStartTime(t *testing.T) {
	old := startOf
	startOf = func(int) (time.Time, bool) { return time.Time{}, false }
	defer func() { startOf = old }()
	now := time.Now()
	h := &Holder{PID: os.Getpid(), Since: now.Add(-7 * time.Hour)}
	if r := StaleReason(h, now, pidAlive, time.Hour); !strings.Contains(r, "6 hours") {
		t.Errorf("no start time, 7h old: %q", r)
	}
	h.Since = now.Add(-5 * time.Hour)
	if r := StaleReason(h, now, pidAlive, time.Hour); r != "" {
		t.Errorf("no start time, 5h old: %s", r)
	}
}

// The reviewer's case: a live hub run took e2e, then waited 6h1m by the wall clock. A second holder must not take it.
func TestALiveHolderOfSixHoursKeepsItsLock(t *testing.T) {
	old := startOf
	started := time.Now().Add(-8 * time.Hour)
	startOf = func(int) (time.Time, bool) { return started, true }
	defer func() { startOf = old }()
	dir := t.TempDir()
	h := Holder{PID: os.Getpid(), RunID: "hub-run-1", Repo: "a", Nonce: "n1", Since: time.Now().UTC().Add(-6*time.Hour - time.Minute)}
	b, _ := json.Marshal(h)
	if err := os.WriteFile(Path(dir, "e2e"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	rel, err := Acquire(ctx, dir, "e2e", Holder{PID: os.Getpid(), RunID: "other"}, pidAlive, nil)
	if err == nil {
		rel()
		t.Fatal("a second holder took e2e while the live hub run still holds it")
	}
}
