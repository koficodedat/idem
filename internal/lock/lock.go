// Package lock is the machine-wide `exclusive:` lock (design §4.5), ported from beta's e2e lock: one holder at
// a time across repos and worktrees, taken atomically, stale only when its holder is provably gone.
package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"
)

// Holder is what a lock file records.
type Holder struct {
	PID   int    `json:"pid"`
	PGID  int    `json:"pgid,omitempty"` // a host command's process group (idem lock), alive while it is
	RunID string `json:"run"`
	Nonce string `json:"nonce"` // unique per acquisition: release removes only its own lock
	Repo  string `json:"repo"`
	Sha   string `json:"sha"`
	Job   string `json:"job,omitempty"` // the scheduler's lease and ticket holders name their job (design §4.8)
	// Version is the idem release that wrote the record. A record without one comes from an idem older than this field:
	// `idem doctor` reads that to say whether the old scheduler store can go (hub plan 12.1). Nothing else reads it.
	Version string    `json:"version,omitempty"`
	Since   time.Time `json:"since"`
	// Heavy marks an `idem lock --heavy` holder: its lock lives only while its idem does, since the command's
	// timeout dies with idem, and a waiter stops the group it leaves (design §4.8.7). Set on lock files only.
	Heavy bool `json:"heavy,omitempty"`
	// PGIDAt is when PGID was recorded, after the group's leader started: a leader that started later is another
	// process that reuses the number, and its group is never signaled (OwnsGroup).
	PGIDAt time.Time `json:"pgidAt,omitzero"`
}

const (
	// PIDReuse: a lock held this long by a live pid is treated as stale (the pid was probably reused), unless the pid's
	// process start time can be read and says it started before the lock was taken.
	PIDReuse = 6 * time.Hour
	// UnreadableGrace: an unreadable lock this young may be mid-rename; treat it as live.
	UnreadableGrace = 5 * time.Second
	pollEvery       = time.Second
	retryEvery      = 50 * time.Millisecond
	remindEvery     = 30 * time.Second
)

// Alive decides whether a holder still protects anything: its pid exists, or one of its run's containers is
// still running (an idem killed outright leaves containers behind, design §4.5).
type Alive func(Holder) bool

// StaleReason says why a lock no longer protects anything, or "" while its holder is live. Pure.
func StaleReason(h *Holder, now time.Time, alive Alive, fileAge time.Duration) string {
	if h == nil || h.PID <= 0 {
		if fileAge < UnreadableGrace {
			return ""
		}
		return "unreadable lock file"
	}
	if !alive(*h) {
		return fmt.Sprintf("pid %d has exited and none of its containers is running", h.PID)
	}
	// A holder's age counts from when its command started (PGIDAt, `idem lock`), when known: Since is stamped when the
	// lock is taken, before any wait for the machine, and the command's timeout counts from its start.
	at := h.Since
	if !h.PGIDAt.IsZero() {
		at = h.PGIDAt
	}
	if at.IsZero() || now.Sub(at) > PIDReuse {
		// A live pid is a reused one only if its process started after the holder took the lock. A long-lived holder
		// (a hub run that waited for room, or ran one long job) started before it, however long ago that was. Where
		// start times cannot be read, age is all there is: over 6 hours is taken as a reused pid.
		if !at.IsZero() {
			if after, known := StartedAfter(h.PID, at); known {
				if after {
					return fmt.Sprintf("pid %d started after it was taken over 6 hours ago (its pid was reused)", h.PID)
				}
				return ""
			}
		}
		return fmt.Sprintf("pid %d has held it for over 6 hours (its pid was probably reused)", h.PID)
	}
	return ""
}

// Path is the lock file for name under dir.
func Path(dir, name string) string { return filepath.Join(dir, name+".lock") }

// Acquire waits for the lock and takes it. It returns a release function, or ctx's error if ctx ends first.
// note, when non-nil, receives progress lines ("waiting for e2e …", "removed a stale lock …"). While the lock is held
// it tries again every second.
func Acquire(ctx context.Context, dir, name string, me Holder, alive Alive, note func(string)) (func(), error) {
	return AcquireEvery(ctx, dir, name, me, alive, note, pollEvery)
}

// AcquireEvery is Acquire that tries again every poll while the lock is held: shorter for a lock held only briefly,
// such as the scheduler's admit lock, whose waiters' time counts against limits.run (design §4.8.5).
func AcquireEvery(ctx context.Context, dir, name string, me Holder, alive Alive, note func(string), poll time.Duration) (func(), error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if note == nil {
		note = func(string) {}
	}
	if !lockName.MatchString(name) {
		return nil, fmt.Errorf("lock name %q: use a-z, 0-9 and -", name)
	}
	file := Path(dir, name)
	started := time.Now()
	var lastNote time.Time
	for {
		if err := ctx.Err(); err != nil { // before every attempt, the first included
			return nil, err
		}
		me.Since = time.Now().UTC()
		me.Nonce = nonce()
		record, _ := json.Marshal(me)
		ok, err := create(file, append(record, '\n'))
		if err != nil {
			return nil, err
		}
		if ok {
			if !lastNote.IsZero() {
				note(fmt.Sprintf("%s lock taken after %s", name, time.Since(started).Round(time.Second)))
			}
			held := me
			var once sync.Once
			return func() { once.Do(func() { release(file, held) }) }, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		st, err := os.Stat(file)
		if err != nil {
			sleep(ctx, retryEvery) // released between our attempt and now
			continue
		}
		raw, _ := os.ReadFile(file)
		holder := parse(raw)
		if heavyGone(holder) {
			// The holder's idem is gone and with it the command's timeout: the lock is stale whatever its group does.
			// The group is stopped only while it is still the one the holder recorded; one that is not (gone, another
			// user's, a reused number, this process's own) is left alone.
			why := fmt.Sprintf("pid %d has exited", holder.PID)
			if OwnsGroup(holder.PGID, holder.PGIDAt) {
				ReapGroupCtx(ctx, holder.PGID, holder.PGIDAt, groupGrace)
				if OwnsGroup(holder.PGID, holder.PGIDAt) {
					sleep(ctx, retryEvery) // a member outlived the reap, or ctx ended; try again
					continue
				}
				why += "; its command's process group was stopped"
			}
			if removeStale(file, inode(st), raw) {
				note(fmt.Sprintf("removed a stale %s lock (%s)", name, why))
			}
			continue
		}
		if why := StaleReason(holder, time.Now(), alive, time.Since(st.ModTime())); why != "" {
			if removeStale(file, inode(st), raw) {
				note(fmt.Sprintf("removed a stale %s lock (%s)", name, why))
			} else {
				sleep(ctx, retryEvery)
			}
			continue
		}
		if now := time.Now(); lastNote.IsZero() || now.Sub(lastNote) >= remindEvery {
			who := "a run starting up"
			if holder != nil {
				who = holder.Repo
				if holder.Sha != "" {
					who += " @ " + short(holder.Sha)
				}
				who += fmt.Sprintf(", pid %d", holder.PID)
			}
			note(fmt.Sprintf("waiting for %s (%s, %s so far)", name, who, time.Since(started).Round(time.Second)))
			lastNote = now
		}
		sleep(ctx, poll)
	}
}

func parse(raw []byte) *Holder {
	var h Holder
	if len(raw) == 0 || json.Unmarshal(raw, &h) != nil {
		return nil
	}
	return &h
}

// Held is the holder lock name under dir records now, or nil when it is free or its file can't be read. A job still
// waiting for the lock when its run ends names it (design §4.8.5).
func Held(dir, name string) *Holder {
	raw, err := os.ReadFile(Path(dir, name))
	if err != nil {
		return nil
	}
	return parse(raw)
}

// Name names the holder for a message: "beta e2e @ 3f1c2ab", its repo, job and commit as far as it records them.
func (h Holder) Name() string {
	s := h.Repo
	if s == "" {
		s = "another run"
	}
	if h.Job != "" {
		s += " " + h.Job
	}
	if h.Sha != "" {
		s += " @ " + short(h.Sha)
	}
	return s
}

var lockName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func nonce() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func privateName(file, tag string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s.%s.%d.%s", file, tag, os.Getpid(), hex.EncodeToString(b))
}

// guard serializes every change to a lock file (create, release, stale removal, pgid update) across processes
// with flock on a companion file: a stale-removal can then never remove a record created after it judged.
// flock is released by the kernel if the process dies.
func guard(file string) (func(), error) {
	f, err := os.OpenFile(file+".guard", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// create makes the lock atomically: write a private file, hard-link it into place (link fails if the lock
// exists), so nobody ever reads a half-written lock.
func create(file string, record []byte) (bool, error) {
	unlock, err := guard(file)
	if err != nil {
		return false, err
	}
	defer unlock()
	tmp := privateName(file, "new")
	if err := os.WriteFile(tmp, record, 0o644); err != nil {
		return false, err
	}
	defer os.Remove(tmp)
	if err := os.Link(tmp, file); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// removeStale removes the lock only if, under the guard, it is still the file judged stale (same inode and
// content). Nothing else can change the file meanwhile, so a newer holder's record is never removed.
func removeStale(file string, ino uint64, raw []byte) bool {
	unlock, err := guard(file)
	if err != nil {
		return false
	}
	defer unlock()
	st, err := os.Stat(file)
	if err != nil {
		return false
	}
	now, err := os.ReadFile(file)
	if err != nil || inode(st) != ino || string(now) != string(raw) {
		return false
	}
	return os.Remove(file) == nil
}

func release(file string, me Holder) {
	unlock, err := guard(file)
	if err != nil {
		return
	}
	defer unlock()
	raw, _ := os.ReadFile(file)
	if h := parse(raw); h != nil && h.Nonce == me.Nonce && h.PID == me.PID {
		_ = os.Remove(file)
	}
}

func inode(st os.FileInfo) uint64 {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return uint64(s.Ino)
	}
	return 0
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// SetPGID records a host command's process group in the lock this process holds (idem lock), and when: call it only
// after the command started, so its leader started before the record (OwnsGroup).
func SetPGID(dir, name string, pgid int) error {
	file := Path(dir, name)
	unlock, err := guard(file)
	if err != nil {
		return err
	}
	defer unlock()
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	h := parse(raw)
	if h == nil || h.PID != os.Getpid() {
		return errors.New("lock is not held by this process")
	}
	h.PGID, h.PGIDAt = pgid, time.Now().UTC()
	b, _ := json.Marshal(h)
	tmp := privateName(file, "pgid")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// groupGrace is how long a gone heavy holder's group gets between SIGTERM and SIGKILL.
var groupGrace = 10 * time.Second

// heavyGone reports an `idem lock --heavy` holder whose idem process is gone while its command's process group
// may live on: stale whatever the group does (design §4.8.7).
func heavyGone(h *Holder) bool {
	if h == nil || !h.Heavy || h.PGID <= 0 || h.PID <= 0 {
		return false
	}
	return !PIDAlive(h.PID)
}

// killFn sends signals to processes and groups; tests replace it to see what would be sent. startOf reads a process's
// start time.
var (
	killFn  = syscall.Kill
	startOf = procStart
)

// leaderMargin allows for the clocks a leader's start time and a record's time are read from. OwnsGroup uses it, and
// a signal depends on it, so it is tight.
const leaderMargin = time.Second

// StartedAfter reports whether live process pid started after at (beyond startMargin), and whether its start time
// could be read at all. A record a process wrote at at names a reused pid when the pid's process started after it.
// Both times are wall-clock, so a machine asleep in between changes nothing.
func StartedAfter(pid int, at time.Time) (after, known bool) {
	start, ok := startOf(pid)
	if !ok {
		return false, false
	}
	return start.After(at.Add(startMargin)), true
}

// OwnsGroup reports whether process group pgid is still the group idem recorded at recorded, so that idem may signal
// it. Never: a pgid of 1 or less (kill(-1) signals every process the user owns), this process's own group or pid, the
// parent's group (the shell or git running idem), a record with no time, a group with no member (ESRCH), a group
// only another user's processes are in (EPERM: never ours, and it cannot be stopped), or a group whose leader started
// after the record (the number was reused), or whose leader has exited where start times can be read (it cannot be
// told from a reused number).
func OwnsGroup(pgid int, recorded time.Time) bool {
	if pgid <= 1 || recorded.IsZero() || pgid == syscall.Getpgrp() || pgid == os.Getpid() {
		return false
	}
	if parent, err := syscall.Getpgid(os.Getppid()); err == nil && pgid == parent {
		return false
	}
	if killFn(-pgid, 0) != nil {
		return false
	}
	// Where a live process's start time can be read (startKnown), an unknown one means the leader has exited, and
	// then the group may be a reused number whose new leader exited (`cat log | less` once cat is gone): never ours.
	// The cost: a gone holder's own leftovers whose leader has exited are not stopped. Its lease and lock are still
	// dropped and the slot freed: a leak, never a wrong kill.
	start, ok := startOf(pgid)
	if !ok {
		return !startKnown
	}
	return !start.After(recorded.Add(leaderMargin))
}

// ReapGroupCtx stops a group idem recorded at recorded and that a holder left behind: SIGTERM, then SIGKILL after
// grace or as soon as ctx ends, and returns once the group is no longer the recorded one (gone), or after grace+5s,
// or once ctx has ended and SIGKILL was sent. Before each signal it checks OwnsGroup again, so it never signals a
// group that is not the recorded one.
func ReapGroupCtx(ctx context.Context, pgid int, recorded time.Time, grace time.Duration) {
	if !OwnsGroup(pgid, recorded) {
		return
	}
	_ = killFn(-pgid, syscall.SIGTERM)
	killAt := time.Now().Add(grace)
	giveUp := killAt.Add(5 * time.Second)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if !OwnsGroup(pgid, recorded) {
			return
		}
		if ended := ctx.Err() != nil; ended || time.Now().After(killAt) {
			_ = killFn(-pgid, syscall.SIGKILL)
			if ended {
				return
			}
		}
		if time.Now().After(giveUp) {
			return
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}

// ReapGroup stops whatever is left of this process's own command's group (idem lock, after the command's leader
// exited): SIGTERM, SIGKILL after grace, and returns once no member remains (or after grace+5s). A lock protecting
// the group's work is released only after this returns. A group someone else recorded is stopped with
// ReapGroupCtx, which checks it is still the recorded one.
func ReapGroup(pgid int, grace time.Duration) {
	if pgid <= 1 || pgid == syscall.Getpgrp() || syscall.Kill(-pgid, 0) != nil {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	killAt := time.Now().Add(grace)
	giveUp := killAt.Add(5 * time.Second)
	for syscall.Kill(-pgid, 0) == nil && time.Now().Before(giveUp) {
		if time.Now().After(killAt) {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
