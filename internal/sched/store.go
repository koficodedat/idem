package sched

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/koficodedat/idem/internal/lock"
)

// Store is the daemonless scheduler state (design §4.8.1): tickets and leases as files under Dir, changed only
// under the admit lock (tickets, admission) or by their owner (a lease's heartbeat and release). Nothing is
// resident; a dead process's files are reaped by the next process that looks, by the §4.5 rule.
type Store struct {
	Dir string
	// Alive says whether a holder still protects anything (its pid, or a running container of its run). Nil
	// means pid-only.
	Alive lock.Alive
	// Sample reads the machine. Nil means no reading, which Admission refuses on.
	Sample func(context.Context) (Sample, error)
	// Readings, when set, is shared by the process's samplers: a waiter decides on its newest reading (the run's
	// monitor reads the machine every 5 s) instead of sampling again while that is at most sampleFresh old (design
	// §4.8.3). Nil means every decision samples for itself.
	Readings *Readings
	// Reap, when set, removes what an orphan's run left running (its containers): a waiter calls it, without the
	// admit lock, for each lease whose pid is gone while Alive still finds it alive, at most once a minute per lease,
	// then tries again (design §4.8.3, "A holder that is gone"). It should give up on its own after a while.
	Reap func(ctx context.Context, o Orphan)

	// Zero values mean the §4.8.3 defaults: heavy admissions 3 s apart (Spacing) and light ones 1 s apart
	// (LightSpacing, never more than Spacing), a 5 s heartbeat, polling from 1 s to 5 s.
	Spacing, LightSpacing, Heartbeat, PollMin, PollMax time.Duration

	// clock is what a reading's age is judged by; nil means time.Now. Tests set it.
	clock func() time.Time
	// slept, when set, hears every wait a waiter chooses between passes, before it waits. Tests set it.
	slept func(time.Duration)
}

func (s Store) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// SpacingPrefix starts the note of a head that waits only for the spacing between admissions.
const SpacingPrefix = "next in line; admissions are spaced "

const (
	DefaultSpacing      = 3 * time.Second
	DefaultLightSpacing = time.Second
	DefaultHeartbeat    = 5 * time.Second
	DefaultPollMin      = time.Second
	DefaultPollMax      = 5 * time.Second
	remindEvery         = 30 * time.Second
)

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (s Store) alive(h lock.Holder) bool {
	if s.Alive != nil {
		return s.Alive(h)
	}
	return pidAlive(h.PID)
}

// pidAlive: the process exists and is not a zombie (lock.PIDAlive).
func pidAlive(pid int) bool { return lock.PIDAlive(pid) }

// groupAlive reports whether process group pgid still has a member.
func groupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// groupGrace is how long a gone heavy lock holder's process group has between SIGTERM and SIGKILL, as `idem lock`
// gives its own command.
const groupGrace = 10 * time.Second

func (s Store) ticketDir() string { return filepath.Join(s.Dir, "tickets") }
func (s Store) leaseDir() string  { return filepath.Join(s.Dir, "leases") }

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Ticket is a place in its lane's queue. Tickets are taken in the order the runs asked.
type Ticket struct {
	ID   string
	Seq  int
	who  lock.Holder
	path string
	// place, lane and ask (its memory) are what the waiter wants; why and kind are the note last written to the file.
	// All are only used by the waiter's own process.
	place Place
	lane  Lane
	ask   Pool
	why   string
	kind  string
	// tried is when the waiter last tried to clear each lease (cleanup), by lease ID.
	tried map[string]time.Time
}

// Cancel gives up the place. Admit does this itself when it fails.
func (t *Ticket) Cancel() { _ = os.Remove(t.path) }

// ticketFile is a ticket on disk. Place, Lane, Ask (its memory) and Why let `idem status` and `idem load` say what a
// waiter is waiting for; a ticket from an older idem lacks them and reads as zeros, and with no lane it is light. A
// 0.3 ticket also holds a CPU ask in Ask and a Floor: read as the ask's memory alone, and nothing. Kind is the kind
// of the last note: the other lane reads it to see an oversized head (KindOversized). An older idem ignores it, and a
// ticket without it is not oversized.
type ticketFile struct {
	Holder lock.Holder
	Place  Place  `json:",omitempty"`
	Lane   Lane   `json:",omitempty"`
	Ask    Pool   `json:",omitempty"`
	Why    string `json:",omitempty"`
	Kind   string `json:",omitempty"`
}

func (t *Ticket) file() []byte {
	raw, _ := json.Marshal(ticketFile{Holder: t.who, Place: t.place, Lane: t.lane, Ask: t.ask, Why: t.why, Kind: t.kind})
	return raw
}

// Ticket takes the next place in the light lane, for a container job that has not said what it asks.
func (s Store) Ticket(ctx context.Context, who lock.Holder) (*Ticket, error) {
	return s.TicketFor(ctx, who, InVM, Light, 0)
}

// TicketFor takes the next place in lane's queue for a job at place whose memory ask is memAsk (design §4.8.3).
// Its lease is written as 0.4 writes one (design §4.8.1).
func (s Store) TicketFor(ctx context.Context, who lock.Holder, place Place, lane Lane, memAsk int64) (*Ticket, error) {
	return s.newTicket(ctx, who, &Ticket{place: place, lane: lane.orLight(), ask: Pool{Mem: memAsk}})
}

func (s Store) newTicket(ctx context.Context, who lock.Holder, t *Ticket) (*Ticket, error) {
	if err := os.MkdirAll(s.ticketDir(), 0o755); err != nil {
		return nil, err
	}
	rel, err := s.lock(ctx, who, nil)
	if err != nil {
		return nil, err
	}
	defer rel()
	s.reapTickets("")
	seq := 1
	for _, e := range s.tickets() {
		if e.seq >= seq {
			seq = e.seq + 1
		}
	}
	id := newID()
	who.Since = time.Now().UTC()
	t.ID, t.Seq, t.who, t.path = id, seq, who, filepath.Join(s.ticketDir(), fmt.Sprintf("%010d-%s", seq, id))
	if err := writeAtomic(t.path, t.file()); err != nil {
		return nil, err
	}
	return t, nil
}

// admitRetry is how often a waiter tries the admit lock again. It is held for a few file reads and writes (never for
// a machine sample), and every wait for it counts against limits.run (design §4.8.5).
const admitRetry = 50 * time.Millisecond

func (s Store) lock(ctx context.Context, who lock.Holder, note func(string)) (func(), error) {
	me := lock.Holder{PID: os.Getpid(), RunID: who.RunID, Repo: who.Repo, Sha: who.Sha}
	// The admit lock guards scheduler files only: its holder is alive while its process is, whatever its containers do.
	return lock.AcquireEvery(ctx, s.Dir, "admit", me, func(h lock.Holder) bool { return pidAlive(h.PID) }, note, admitRetry)
}

type ticketEntry struct {
	seq  int
	id   string
	path string
	who  lock.Holder
	ok   bool // the file was readable
	age  time.Duration
	f    ticketFile
}

func (s Store) tickets() []ticketEntry {
	es, _ := os.ReadDir(s.ticketDir())
	var out []ticketEntry
	for _, e := range es {
		name := e.Name()
		i := strings.IndexByte(name, '-')
		if i < 0 || strings.Contains(name, ".tmp") {
			continue // a file mid-write, or something foreign
		}
		seq, err := strconv.Atoi(name[:i])
		if err != nil {
			continue
		}
		te := ticketEntry{seq: seq, id: name[i+1:], path: filepath.Join(s.ticketDir(), name)}
		if st, err := os.Stat(te.path); err == nil {
			te.age = time.Since(st.ModTime())
		}
		if raw, err := os.ReadFile(te.path); err == nil {
			var f ticketFile
			if json.Unmarshal(raw, &f) == nil {
				te.who, te.ok, te.f = f.Holder, true, f
			}
		}
		out = append(out, te)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	return out
}

// reapTickets removes the tickets of waiters that are gone, except the ticket named own (the caller's: a waiter never
// takes its own place away). Called with the admit lock held.
func (s Store) reapTickets(own string) {
	for _, t := range s.tickets() {
		if t.id != own && t.stale(time.Now()) != "" {
			_ = os.Remove(t.path)
		}
	}
}

// stale says why a ticket holds no place, or "" while its waiter waits. A ticket is judged by its waiter's pid alone:
// a waiting job has no containers of its own, and its run's containers are covered by their leases (design §4.8.1).
// The waiter's process wrote the ticket, so it started before the ticket's Since: a live pid whose process started
// after that is a reused number. Where start times cannot be read, the 6-hour rule bounds a reused pid's ticket.
func (t ticketEntry) stale(now time.Time) string {
	var h *lock.Holder
	if t.ok {
		h = &t.who
	}
	if why := lock.StaleReason(h, now, func(h lock.Holder) bool { return pidAlive(h.PID) }, t.age); why != "" {
		return why
	}
	if after, known := lock.StartedAfter(t.who.PID, t.who.Since); known && after {
		return fmt.Sprintf("pid %d started after its ticket was written (its pid was reused)", t.who.PID)
	}
	return ""
}

// record is a lease file: the lease, who holds it, and the last heartbeat.
type record struct {
	Lease  Lease
	Holder lock.Holder
	Beat   time.Time
}

// Handle is a held lease. Its heartbeat keeps the file fresh and publishes the measured use.
type Handle struct {
	s    Store
	path string

	mu  sync.Mutex // guards rec
	rec record
	// wmu orders the writes: a snapshot is taken and written under it, so the last one taken is the last one
	// written. released is guarded by wmu.
	wmu      sync.Mutex
	released bool
	stop     chan struct{}
	done     chan struct{}
	once     sync.Once
}

// Lease is a copy of the lease as last written.
func (h *Handle) Lease() Lease {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rec.Lease
}

// SetMeasured records what the lease uses now and writes it out before it returns. After Release it does
// nothing to the file.
func (h *Handle) SetMeasured(p Pool) {
	h.mu.Lock()
	h.rec.Lease.Measured = p
	h.mu.Unlock()
	h.write()
}

// SetPGID records the process group of a host command the lease covers (`idem lock`), and writes it out before it
// returns. The lease is written before the command starts, so the group is known only now (design §4.8.7).
func (h *Handle) SetPGID(pgid int) {
	h.mu.Lock()
	h.rec.Holder.PGID, h.rec.Holder.PGIDAt = pgid, time.Now().UTC()
	h.mu.Unlock()
	h.write()
}

// Release gives the lease up. Safe to call twice.
func (h *Handle) Release() {
	h.once.Do(func() {
		close(h.stop)
		<-h.done
		h.wmu.Lock()
		h.released = true
		_ = os.Remove(h.path)
		h.wmu.Unlock()
	})
}

// write stamps the heartbeat and writes the lease file, unless the lease was released.
func (h *Handle) write() {
	h.wmu.Lock()
	defer h.wmu.Unlock()
	if h.released {
		return
	}
	h.mu.Lock()
	h.rec.Beat = time.Now().UTC()
	raw, _ := json.Marshal(h.rec)
	h.mu.Unlock()
	_ = writeAtomic(h.path, raw)
}

// start writes l as a new lease held by who: l carries the place, lane, quota and the CPU and memory figures; start
// fills in the rest.
func (s Store) start(who lock.Holder, l Lease) (*Handle, error) {
	if err := os.MkdirAll(s.leaseDir(), 0o755); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	who.Since = now
	id := newID()
	l.ID, l.Repo, l.Sha, l.Job, l.Admitted = id, who.Repo, who.Sha, who.Job, now
	h := &Handle{
		s:    s,
		path: filepath.Join(s.leaseDir(), id+".json"),
		rec: record{
			Lease:  l,
			Holder: who,
			Beat:   now,
		},
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	h.write()
	if _, err := os.Stat(h.path); err != nil {
		return nil, fmt.Errorf("writing lease: %w", err)
	}
	go func() {
		defer close(h.done)
		t := time.NewTicker(or(s.Heartbeat, DefaultHeartbeat))
		defer t.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-t.C:
				h.write()
			}
		}
	}()
	return h, nil
}

// RegisterLane takes a lease in lane without waiting: for observe mode, which counts jobs but never delays them. It is
// a 0.4 lease (design §4.8.1): Ask and Grant zero, and Weight {legacyCPU, else 1 core; memAsk} for older readers.
// legacyCPU is the cap for a heavy job (HeavyQuota), 0 when unknown or light.
func (s Store) RegisterLane(who lock.Holder, place Place, lane Lane, memAsk int64, legacyCPU float64) (*Handle, error) {
	if lane.orLight() != Heavy {
		legacyCPU = 0
	}
	return s.start(who, Lease{Place: place, Lane: lane.orLight(), Weight: leaseWeight(legacyCPU, memAsk)})
}

// leaseFile is a lease file as read, with the holder when the file parsed.
type leaseFile struct {
	path   string
	rec    record
	holder *lock.Holder
	age    time.Duration
}

func (s Store) leaseFiles() []leaseFile {
	es, _ := os.ReadDir(s.leaseDir())
	var out []leaseFile
	for _, e := range es {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		f := leaseFile{path: filepath.Join(s.leaseDir(), e.Name())}
		raw, err := os.ReadFile(f.path)
		if err != nil {
			continue
		}
		if json.Unmarshal(raw, &f.rec) == nil && f.rec.Holder.PID > 0 {
			f.holder = &f.rec.Holder
		}
		if st, err := os.Stat(f.path); err == nil {
			f.age = time.Since(st.ModTime())
		}
		out = append(out, f)
	}
	return out
}

// leaseState is what a lease file is to a reader.
type leaseState int

const (
	leaseLive leaseState = iota
	// leaseStale: its holder is gone (the §4.5 rule). Any reader removes it.
	leaseStale
	// leaseOrphan: its idem process is gone, but Alive still finds it alive by its run's containers. It still counts;
	// a waiter reaps the containers (Store.Reap), and the lease is then stale (design §4.8.3).
	leaseOrphan
	// leaseGroupLeft: a heavy `idem lock` lease whose idem process is gone while its command's process group, still the
	// recorded one, runs. It is stale whatever the group does (design §4.8.7), but it still counts until a waiter has
	// stopped the group; then it is stale and the next read removes it.
	leaseGroupLeft
)

// judge says what a lease file is. A heavy lease with a recorded process group (a heavy `idem lock`) is alive only
// while its idem pid lives: Alive, which keeps a lock alive while its group lives, is not asked. The pid decides
// first, and a group is never stopped while the pid lives: a lease older than lock.PIDReuse with a live pid (the
// pid was probably reused) is dropped, its group left alone. With the pid gone, the group is stopped only while it
// is still the one the holder recorded (lock.OwnsGroup); any other group (gone, another user's, a reused number,
// this process's own) is not idem's to stop, and the lease is dropped.
func (s Store) judge(f leaseFile, now time.Time) leaseState {
	if h := f.holder; h != nil && h.PGID > 0 && f.rec.Lease.Lane == Heavy {
		if pidAlive(h.PID) {
			if lock.StaleReason(h, now, func(lock.Holder) bool { return true }, f.age) != "" {
				return leaseStale
			}
			return leaseLive
		}
		if lock.OwnsGroup(h.PGID, h.PGIDAt) {
			return leaseGroupLeft
		}
		return leaseStale
	}
	if lock.StaleReason(f.holder, now, s.alive, f.age) != "" {
		return leaseStale
	}
	// A lock holder's process group keeps a plain lock lease alive (§4.5): it has no containers to reap.
	if s.Alive != nil && f.holder != nil && f.holder.PGID == 0 && !pidAlive(f.holder.PID) {
		return leaseOrphan
	}
	return leaseLive
}

// asLease is the lease a file holds, as the readers count it.
func (f leaseFile) asLease() Lease {
	l := f.rec.Lease
	if l.Ask == (Pool{}) && l.Grant == (Pool{}) {
		// A 0.4 lease, or one from an idem older than grants, has only a weight. Read so, the weight stands
		// for both, as it did for 0.3.
		l.Ask, l.Grant = l.Weight, l.Weight
	}
	return l
}

// Leases lists the live leases, oldest first, and removes those whose holder is gone. Orphans and gone heavy lock
// holders are listed, since they still use the machine; only a waiter clears them (cleanup).
func (s Store) Leases() []Lease {
	ls, _ := s.scan()
	return ls
}

// LiveLeases is Leases that removes nothing: a lease whose holder is gone is left out of the list and left on disk. For
// a reader that only looks (idem doctor).
func (s Store) LiveLeases() []Lease {
	var out []Lease
	now := time.Now()
	for _, f := range s.leaseFiles() {
		if s.judge(f, now) != leaseStale {
			out = append(out, f.asLease())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Admitted.Before(out[j].Admitted) })
	return out
}

// HolderRecords lists the holders of the live leases and of the tickets whose waiter is alive, as their files record
// them. It only reads: nothing is removed, however stale a file is. `idem doctor` uses it to see which idem versions
// still write to the store.
func (s Store) HolderRecords() []lock.Holder {
	var out []lock.Holder
	now := time.Now()
	for _, f := range s.leaseFiles() {
		if f.holder != nil && s.judge(f, now) != leaseStale {
			out = append(out, *f.holder)
		}
	}
	for _, t := range s.tickets() {
		if t.ok && t.stale(now) == "" {
			out = append(out, t.who)
		}
	}
	return out
}

// cleanup is what a waiter clears before it waits again (design §4.8.3, "A holder that is gone"): the orphans' runs to
// reap and the gone heavy lock holders' process groups to stop. It is done without the admit lock: a reap or a stop
// can take seconds, and every other waiter would wait for it. The leases count until they are gone, so admission
// stays right meanwhile.
type cleanup struct {
	orphans []Orphan
	groups  []Orphan // a heavy lock lease, its holder and the group it recorded
}

func (c cleanup) empty() bool { return len(c.orphans)+len(c.groups) == 0 }

// retryCleanup is how long a waiter leaves a lease it tried to clear before trying it again: a reap that failed is
// not retried on every poll.
const retryCleanup = time.Minute

// scan is Leases, and what a waiter could clear, in one pass: Alive (for an orphan, a Docker call) is asked once per
// lease.
func (s Store) scan() ([]Lease, cleanup) {
	var out []Lease
	var c cleanup
	now := time.Now()
	for _, f := range s.leaseFiles() {
		switch s.judge(f, now) {
		case leaseStale:
			_ = os.Remove(f.path)
			continue
		case leaseGroupLeft:
			c.groups = append(c.groups, Orphan{Lease: f.rec.Lease, Holder: *f.holder})
		case leaseOrphan:
			c.orphans = append(c.orphans, Orphan{Lease: f.rec.Lease, Holder: *f.holder})
		}
		out = append(out, f.asLease())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Admitted.Before(out[j].Admitted) })
	sort.Slice(c.orphans, func(i, j int) bool { return c.orphans[i].Lease.Admitted.Before(c.orphans[j].Lease.Admitted) })
	return out, c
}

// due is the part of c that waiter t has not tried within retryCleanup, and that it can clear: orphans only with a
// Reap.
func (s Store) due(c cleanup, t *Ticket, now time.Time) cleanup {
	var out cleanup
	fresh := func(o Orphan) bool { at, ok := t.tried[o.Lease.ID]; return !ok || now.Sub(at) >= retryCleanup }
	for _, o := range c.groups {
		if fresh(o) {
			out.groups = append(out.groups, o)
		}
	}
	if s.Reap != nil {
		for _, o := range c.orphans {
			if fresh(o) {
				out.orphans = append(out.orphans, o)
			}
		}
	}
	return out
}

// clear stops the gone heavy lock holders' groups (lock.ReapGroupCtx: only while each is still the recorded group,
// SIGTERM then SIGKILL, at once when ctx ends) and reaps the orphans' runs. The admit lock is not held. The leases
// are left for the next read, which finds them stale once their group or containers are gone.
func (s Store) clear(ctx context.Context, c cleanup, t *Ticket) {
	now := time.Now()
	for _, o := range c.groups {
		if ctx.Err() != nil {
			break // a stop now would be an immediate SIGKILL, with no grace
		}
		t.tried[o.Lease.ID] = now
		lock.ReapGroupCtx(ctx, o.Holder.PGID, o.Holder.PGIDAt, groupGrace)
	}
	for _, o := range c.orphans {
		t.tried[o.Lease.ID] = now
		if ctx.Err() == nil {
			s.Reap(ctx, o)
		}
	}
}

// reread lists the leases again a moment after scan read known: one released since is gone, one taken since is
// judged, and one in known is not judged again, so an orphan costs no second Docker call under the admit lock.
// Nothing is removed.
func (s Store) reread(known []Lease) []Lease {
	seen := make(map[string]bool, len(known))
	for _, l := range known {
		seen[l.ID] = true
	}
	var out []Lease
	now := time.Now()
	for _, f := range s.leaseFiles() {
		if !seen[f.rec.Lease.ID] && s.judge(f, now) == leaseStale {
			continue
		}
		out = append(out, f.asLease())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Admitted.Before(out[j].Admitted) })
	return out
}

// Orphan is a lease whose idem process is gone while its holder is still alive by its containers, and who held it.
type Orphan struct {
	Lease  Lease
	Holder lock.Holder
}

// Orphans lists the leases whose holder's process is gone but which Alive still finds alive: a killed idem whose
// containers run on. Such a lease is not stale (§4.5), so it still counts, and a heavy one holds the heavy slot
// until a waiter reaps its containers by the holder's run (design §4.8.3, "A holder that is gone"); then it is
// stale and the next read removes it. With no Alive (pid only) there are none. Orphans changes nothing.
func (s Store) Orphans() []Orphan {
	if s.Alive == nil {
		return nil
	}
	var out []Orphan
	now := time.Now()
	for _, f := range s.leaseFiles() {
		if s.judge(f, now) == leaseOrphan {
			out = append(out, Orphan{Lease: f.rec.Lease, Holder: *f.holder})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Lease.Admitted.Before(out[j].Lease.Admitted) })
	return out
}

// spacing is how far apart lane's admissions are (design §4.8.3): Spacing for the heavy lane, LightSpacing for the
// light one, which is never wider than the heavy lane's.
func (s Store) spacing(lane Lane) time.Duration {
	heavy := or(s.Spacing, DefaultSpacing)
	if lane.orLight() == Heavy {
		return heavy
	}
	return min(or(s.LightSpacing, DefaultLightSpacing), heavy)
}

// lastAdmitPath is stamped by every admission. idem 0.4 does not read it; an idem 0.3 on the machine spaces its own
// admissions from it.
func (s Store) lastAdmitPath() string { return filepath.Join(s.Dir, "last-admit") }

// laneAdmitPath is stamped by each admission in lane: each lane spaces its own admissions.
func (s Store) laneAdmitPath(lane Lane) string {
	return filepath.Join(s.Dir, "last-admit-"+string(lane.orLight()))
}

// lastAdmit is when lane last admitted a job; zero when never.
func (s Store) lastAdmit(lane Lane) time.Time {
	st, err := os.Stat(s.laneAdmitPath(lane))
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// Admit waits until t is first in the queue, the spacing since the last admission has passed and decide allows
// the job, then takes a lease for ask. It returns ctx's error if ctx ends first, and then t is gone. note
// receives why the run is waiting (queue position, or decide's reason) when its kind or the leases holding it
// change, and every 30 s.
func (s Store) Admit(ctx context.Context, t *Ticket, ask Pool, decide func(Sample, []Lease) Decision, note func(string)) (*Handle, error) {
	return s.AdmitAs(ctx, t, InVM, ask, decide, note)
}

// AdmitAs is Admit for a lease at place (a native run loads the host only). t waits for the head of its own lane:
// the lowest-seq live ticket of that lane, so a heavy ticket never holds back a light one, or the other way round
// (design §4.8.3). The lease is written with the ticket's lane, the quota decide gives, and ask's memory.
func (s Store) AdmitAs(ctx context.Context, t *Ticket, place Place, ask Pool, decide func(Sample, []Lease) Decision, note func(string)) (*Handle, error) {
	if note == nil {
		note = func(string) {}
	}
	var lastKey string
	var lastNote time.Time
	wait := or(s.PollMin, DefaultPollMin)
	if t.tried == nil {
		t.tried = map[string]time.Time{}
	}
	var pre *Reading      // the machine as read for the next decision, without the admit lock
	var decided time.Time // when the reading the last refused decision read was taken
	for {
		h, w, err := s.tryWith(ctx, t, place, ask, decide, pre)
		if err != nil {
			t.Cancel()
			return nil, err
		}
		if h != nil {
			return h, nil
		}
		if !w.clear.empty() {
			s.clear(ctx, w.clear, t) // without the admit lock; then try again at once
			if err := ctx.Err(); err != nil {
				t.Cancel()
				return nil, err
			}
			continue
		}
		if w.sample {
			pre = s.presample(ctx, decided, s.now()) // without the admit lock; then try again at once
			if err := ctx.Err(); err != nil {
				t.Cancel()
				return nil, err // a sample that ended after the queue deadline must not admit
			}
			continue
		}
		if w.decided && pre != nil {
			decided, pre = pre.At, nil // each decision reads the machine anew: a newer reading
		}
		if now := time.Now(); w.key != lastKey || now.Sub(lastNote) >= remindEvery {
			note(w.why)
			lastKey, lastNote = w.key, now
		}
		// A wait on the spacing or on the tickets ahead ends at a known time, or at the latest a spacing after the
		// head is admitted: sleep that long, not the doubling poll, whose time would count against limits.run.
		sleep, double := wait, true
		if w.pace > 0 {
			sleep, double = w.pace, false
		}
		if w.key == "spacing" && s.Sample != nil && (pre == nil || !fresh(pre.At, s.now().Add(sleep))) {
			// The head waits only for the spacing: it reads the machine meanwhile, so the decision when the spacing ends
			// does not wait for a sample (seconds with Docker) on top of it. A kept reading serves only if it is still
			// fresh when the spacing ends.
			start := time.Now()
			if pre = s.presample(ctx, decided, s.now().Add(sleep)); ctx.Err() != nil {
				t.Cancel()
				return nil, ctx.Err()
			}
			sleep = max(sleep-time.Since(start), 0)
		}
		if s.slept != nil {
			s.slept(sleep)
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			t.Cancel()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if !double {
			continue
		}
		if wait *= 2; wait > or(s.PollMax, DefaultPollMax) {
			wait = or(s.PollMax, DefaultPollMax)
		}
	}
}

// waiting is why a job has no lease yet. key is what makes a new note worth printing: the kind of reason plus who
// holds the machine, not the numbers in the text. kind is written to the ticket. clear, when not empty, is what the
// waiter clears before it tries again, at once (no reason is given then). sample asks the waiter to read the machine,
// without the admit lock, and try again at once (no reason either). decided says the pass read its sample. pace, when
// set, is when to try again: what is left of the spacing, or for a job queued behind others in its lane queuedPoll
// (no longer than the spacing).
type waiting struct {
	why, key, kind string
	clear          cleanup
	sample         bool
	decided        bool
	pace           time.Duration
}

// queuedPoll is how often a job queued behind others in its lane looks again, at most: a pass that ends there reads
// a few files and no sample, and the sooner the job finds it is the head, the sooner it samples during the spacing.
const queuedPoll = 500 * time.Millisecond

// sampleFresh is the oldest reading a decision may read, counted from when its sample ended (design §4.8.3: memory
// and pressure as they are now). It holds for a waiter's own sample and for a kept one alike, and it is the monitor's
// poll interval, so a running monitor's newest reading is almost always within it. Proposed.
const sampleFresh = 5 * time.Second

// fresh reports whether a reading that ended at r is at most sampleFresh old at at, on both clocks: the monotonic
// one, which stops while a Mac sleeps, and the wall clock, which does not. A wall clock stepped back (a negative wall
// age) leaves the monotonic age to decide.
func fresh(r, at time.Time) bool {
	return at.Sub(r) <= sampleFresh && at.Round(0).Sub(r.Round(0)) <= sampleFresh
}

// Reading is one sample of the machine and the leases as they were read just before it: a lease never reports use the
// sample does not show (measuredBefore). At is when the sample ended.
type Reading struct {
	Sample Sample
	Before []Lease
	At     time.Time
}

// Readings keeps the newest whole reading a process took, so the run's monitor and its waiters share it (design
// §4.8.3). Safe for concurrent use; a nil *Readings keeps nothing.
type Readings struct {
	mu sync.Mutex
	r  Reading
	ok bool
}

// put keeps r when it is newer than the reading kept.
func (c *Readings) put(r Reading) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ok || r.At.After(c.r.At) {
		c.r, c.ok = r, true
	}
}

// newest is the reading kept, if any. Its Before is shared: read it, never change it.
func (c *Readings) newest() (Reading, bool) {
	if c == nil {
		return Reading{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.r, c.ok
}

// Read reads the leases, then the machine with take, without the admit lock. A whole reading (take gave no error) is
// kept in s.Readings for the process's waiters. The run's monitor reads the machine through it every 5 s.
func (s Store) Read(ctx context.Context, take func(context.Context) (Sample, error)) (Reading, error) {
	var before []Lease
	for _, f := range s.leaseFiles() {
		before = append(before, f.asLease())
	}
	sm, err := take(ctx)
	r := Reading{Sample: sm, Before: before, At: s.now()}
	if err == nil {
		s.Readings.put(r)
	}
	return r, err
}

// presample is the reading the next decision reads: the newest kept one when it was taken after the reading of the
// last refused decision (so each decision reads the machine anew) and is still within sampleFresh at until, else a
// new one. Bounded: a wedged docker must not hold the waiter for limits.queue.
func (s Store) presample(ctx context.Context, after, until time.Time) *Reading {
	if r, ok := s.Readings.newest(); ok && r.At.After(after) && fresh(r.At, until) {
		return &r
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// A partial sample (host read, Docker down) is still passed: Admission refuses on missing capacity and says so.
	r, _ := s.Read(sctx, s.Sample)
	return &r
}

// try is one pass of a waiter, sampling the machine without the admit lock first when the pass needs it.
func (s Store) try(ctx context.Context, t *Ticket, place Place, ask Pool, decide func(Sample, []Lease) Decision) (*Handle, waiting, error) {
	var pre *Reading
	for {
		h, w, err := s.tryWith(ctx, t, place, ask, decide, pre)
		if err != nil || !w.sample {
			return h, w, err
		}
		if pre = s.presample(ctx, time.Time{}, s.now()); ctx.Err() != nil {
			return nil, waiting{}, ctx.Err()
		}
	}
}

// tryWith is one pass under the admit lock: a lease, or the reason there is none yet. A decision reads pre, the
// machine as read before the pass; with none, or one older than sampleFresh, the pass asks for a reading instead.
// The sample is never taken under the lock: it can take seconds, and every other waiter would wait them out.
func (s Store) tryWith(ctx context.Context, t *Ticket, place Place, ask Pool, decide func(Sample, []Lease) Decision, pre *Reading) (*Handle, waiting, error) {
	rel, err := s.lock(ctx, t.who, nil)
	if err != nil {
		return nil, waiting{}, err
	}
	defer rel()
	s.reapTickets(t.ID)
	var ahead []ticketEntry // the tickets of t's lane ahead of it
	var other *ticketEntry  // the other lane's head
	mine := false
	last := 0 // the highest seq in the queue
	for _, e := range s.tickets() {
		last = max(last, e.seq)
		switch {
		case e.id == t.ID:
			mine = true
		case e.f.Lane.orLight() != t.lane:
			if other == nil {
				other = &e
			}
		case !mine:
			ahead = append(ahead, e)
		}
	}
	if !mine {
		// Something removed the ticket while its waiter waits (an older idem's reaper, a person). The waiter takes a
		// new place at the back of its lane: a job never starts without admission.
		t.Seq = last + 1
		t.path = filepath.Join(s.ticketDir(), fmt.Sprintf("%010d-%s", t.Seq, t.ID))
		if err := writeAtomic(t.path, t.file()); err != nil {
			return nil, waiting{}, fmt.Errorf("ticket %s is gone from the queue and cannot be written again: %w", t.ID, err)
		}
	}
	// note records why the job waits in its ticket, so `idem status` and `idem load` can say it; it rewrites the file
	// only when the reason or its kind changes.
	note := func(w waiting) (*Handle, waiting, error) {
		changed := false
		if w.why != t.why {
			t.why, changed = w.why, true
		}
		if w.kind != t.kind {
			t.kind, changed = w.kind, true
		}
		if changed {
			_ = writeAtomic(t.path, t.file())
		}
		return nil, w, nil
	}
	if len(ahead) > 0 {
		who := ahead[0].who
		prefix := QueuedPrefix
		if t.lane == Heavy {
			prefix = HeavyQueuedPrefix
		}
		why := fmt.Sprintf(prefix+"%s%s, position %d", holderName(who.Repo, who.Job, who.Sha),
			ranFor(time.Since(who.Since)), len(ahead)+1)
		return note(waiting{why: why, key: fmt.Sprintf("%s|%s|%d", KindQueued, ahead[0].id, len(ahead)), kind: KindQueued,
			pace: min(s.spacing(t.lane), queuedPoll)})
	}
	// A memory ask over the ceiling on its own is admitted only when no other lease is held (design §4.8.3). While
	// the other lane's head waits for that, this lane starts nothing new, or the moment might never come.
	if other != nil && other.f.Kind == KindOversized {
		why := fmt.Sprintf("waiting for %s to run alone: its memory ask is over the ceiling", holderName(other.who.Repo, other.who.Job, other.who.Sha))
		return note(waiting{why: why, key: KindDrain + "|" + other.id, kind: KindDrain})
	}
	// Each lane spaces its own admissions (design §4.8.3): an admission in the other lane holds back nothing here.
	spacing := s.spacing(t.lane)
	since := time.Since(s.lastAdmit(t.lane))
	if since < 0 {
		// A stamp in the future: the wall clock stepped back since. Waiting for it to catch up would hold the lane
		// for the whole step; the spacing counts as passed instead.
		since = spacing
	}
	if since < spacing {
		why := SpacingPrefix + spacing.String() + " apart"
		// An oversized head keeps its mark while it waits only on the spacing: cleared, it would let the other lane
		// start a job each time the machine empties within the spacing, and the oversized job might never run.
		kind := ""
		if t.kind == KindOversized {
			kind = KindOversized
		}
		// The waiter tries again just as the spacing ends (a few ms after, for the file times' grain).
		left := spacing - since + 5*time.Millisecond
		return note(waiting{why: why, key: "spacing", kind: kind, pace: left})
	}
	// A holder that is gone is cleared first (design §4.8.3, "A holder that is gone"): try returns what to clear, and
	// AdmitAs clears it without the admit lock, then tries again.
	before, found := s.scan()
	if c := s.due(found, t, time.Now()); !c.empty() {
		return nil, waiting{clear: c}, nil
	}
	// What each lease measured is read before the machine is (Read): a lease never reports use the sample does not
	// show. A lease admitted since, or a young lease that starts using its memory while the sample is taken, so still
	// counts at its memory ask (design §4.8.3). The leases themselves are read again here, under the lock, so they are
	// never as old as the reading.
	var sm Sample
	if s.Sample != nil {
		if pre == nil || !fresh(pre.At, s.now()) {
			return nil, waiting{sample: true}, nil
		}
		sm, before = pre.Sample, pre.Before
	}
	leases := measuredBefore(s.reread(before), before)
	if err := ctx.Err(); err != nil {
		return nil, waiting{}, err // a lease check that ended after the queue deadline must not admit
	}
	d := decide(sm, leases)
	if !d.OK {
		// The holders a waiter waits on: every lease, but for the heavy slot only the heavy ones (design §4.8.5:
		// the note repeats when its kind or the holders change).
		ids := make([]string, 0, len(leases))
		for _, l := range leases {
			if d.Kind != KindLane || laneOf(l, laneCPUs(sm)) == Heavy {
				ids = append(ids, l.ID)
			}
		}
		sort.Strings(ids)
		return note(waiting{why: d.Why, key: d.Kind + "|" + strings.Join(ids, ","), kind: d.Kind, decided: true})
	}
	h, err := s.start(t.who, t.leaseFor(place, ask, d))
	if err != nil {
		return nil, waiting{}, err
	}
	_ = writeAtomic(s.laneAdmitPath(t.lane), []byte(h.rec.Lease.ID))
	_ = writeAtomic(s.lastAdmitPath(), []byte(h.rec.Lease.ID))
	_ = os.Remove(t.path)
	return h, waiting{}, nil
}

// leaseFor is the lease an admitted ticket takes, a 0.4 lease (design §4.8.1): its lane and quota, Ask and Grant zero,
// and Weight {the cap for a heavy job, else 1 core; the memory ask} for older readers.
func (t *Ticket) leaseFor(place Place, ask Pool, d Decision) Lease {
	mem := ask.Mem
	if mem == 0 {
		mem = t.ask.Mem
	}
	return Lease{Place: place, Lane: t.lane, Quota: d.Quota, Weight: leaseWeight(d.LegacyCPU, mem)}
}

// measuredBefore gives each lease in now the use it had measured in before, read ahead of the sample. A lease that
// was not there yet has measured nothing the sample can be sure to show.
func measuredBefore(now, before []Lease) []Lease {
	was := make(map[string]Pool, len(before))
	for _, l := range before {
		was[l.ID] = l.Measured
	}
	for i := range now {
		now[i].Measured = was[now[i].ID]
	}
	return now
}

func orStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// writeAtomic writes via a private file and rename, so a reader never sees half a record.
func writeAtomic(path string, raw []byte) error {
	tmp := fmt.Sprintf("%s.tmp%d-%s", path, os.Getpid(), newID())
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Waiter is a run in the queue.
type Waiter struct {
	Seq                        int
	Repo, Sha, RunID, Job, Why string
	Place                      Place
	// Lane is the waiter's queue; a ticket from an older idem is light.
	Lane  Lane
	Since time.Time
	// AskMem is the memory the job asks for.
	AskMem int64
}

// Waiting lists the queued runs of both lanes in ticket order, skipping tickets whose waiter is gone. It changes
// nothing.
func (s Store) Waiting() []Waiter {
	var out []Waiter
	for _, t := range s.tickets() {
		if t.stale(time.Now()) != "" {
			continue
		}
		out = append(out, Waiter{Seq: t.seq, Repo: t.who.Repo, Sha: t.who.Sha, RunID: t.who.RunID, Job: t.who.Job, Why: t.f.Why,
			Place: t.f.Place, Lane: t.f.Lane.orLight(), Since: t.who.Since, AskMem: t.f.Ask.Mem})
	}
	return out
}
