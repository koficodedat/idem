package lock

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Ported from beta scripts/local-ci/lock.test.ts.

func pidAlive(h Holder) bool { return h.PID == os.Getpid() || h.PID == 1 }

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
