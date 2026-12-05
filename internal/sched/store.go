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
	// Decorate, when set, rewrites a waiting reason before it is written to the ticket and passed to note, so
	// `idem status` and the waiter say the same. It runs under the admit lock: it must be quick and must not take it.
	Decorate func(why string) string
	// CapFloor, when set, caps the floor a ticket is taken with, before admission has worked one out (a waiter
	// behind another has no decision of its own): by the ceiling of the smaller pool a container job loads, as
	// admission caps it, so `idem status` and `idem load` agree. Same rules as Decorate.
	CapFloor func(place Place, floor float64) float64

	// Zero values mean the §4.8.3 defaults: admissions 3 s apart, a 5 s heartbeat, polling from 1 s to 5 s.
	Spacing, Heartbeat, PollMin, PollMax time.Duration
}

const (
	DefaultSpacing   = 3 * time.Second
	DefaultHeartbeat = 5 * time.Second
	DefaultPollMin   = time.Second
	DefaultPollMax   = 5 * time.Second
	remindEvery      = 30 * time.Second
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

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (s Store) ticketDir() string { return filepath.Join(s.Dir, "tickets") }
func (s Store) leaseDir() string  { return filepath.Join(s.Dir, "leases") }

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Ticket is a place in the queue. Tickets are taken in the order the runs asked.
type Ticket struct {
	ID   string
	Seq  int
	who  lock.Holder
	path string
	// place, ask and floor are what the waiter wants; why is the note last written to the file. All four are
	// only used by the waiter's own process.
	place Place
	ask   Pool
	floor float64
	why   string
}

// Cancel gives up the place. Admit does this itself when it fails.
func (t *Ticket) Cancel() { _ = os.Remove(t.path) }

// ticketFile is a ticket on disk. Place, Ask, Floor and Why let `idem status` and `idem load` say what a waiter
// is waiting for; a ticket from an older idem lacks them and reads as zeros.
type ticketFile struct {
	Holder lock.Holder
	Place  Place   `json:",omitempty"`
	Ask    Pool    `json:",omitempty"`
	Floor  float64 `json:",omitempty"`
	Why    string  `json:",omitempty"`
}

func (t *Ticket) file() []byte {
	raw, _ := json.Marshal(ticketFile{Holder: t.who, Place: t.place, Ask: t.ask, Floor: t.floor, Why: t.why})
	return raw
}

// Ticket takes the next place in the queue, for a container job that has not said what it asks.
func (s Store) Ticket(ctx context.Context, who lock.Holder) (*Ticket, error) {
	return s.TicketFor(ctx, who, InVM, Pool{})
}

// TicketFor takes the next place in the queue for a job at place that asks for ask.
func (s Store) TicketFor(ctx context.Context, who lock.Holder, place Place, ask Pool) (*Ticket, error) {
	if err := os.MkdirAll(s.ticketDir(), 0o755); err != nil {
		return nil, err
	}
	rel, err := s.lock(ctx, who, nil)
	if err != nil {
		return nil, err
	}
	defer rel()
	s.reapTickets()
	seq := 1
	for _, e := range s.tickets() {
		if e.seq >= seq {
			seq = e.seq + 1
		}
	}
	id := newID()
	who.Since = time.Now().UTC()
	t := &Ticket{ID: id, Seq: seq, who: who, path: filepath.Join(s.ticketDir(), fmt.Sprintf("%010d-%s", seq, id)),
		place: place, ask: ask}
	t.floor = s.firstFloor(t)
	if err := writeAtomic(t.path, t.file()); err != nil {
		return nil, err
	}
	return t, nil
}

// firstFloor is a ticket's floor before admission works one out: a native run or `idem lock` needs its whole ask, a
// container job its floor, capped by CapFloor when set.
func (s Store) firstFloor(t *Ticket) float64 {
	if t.place == OnHost {
		return t.ask.CPU
	}
	f := Floor(t.ask.CPU, 0)
	if s.CapFloor != nil {
		f = s.CapFloor(t.place, f)
	}
	return f
}

func (s Store) lock(ctx context.Context, who lock.Holder, note func(string)) (func(), error) {
	me := lock.Holder{PID: os.Getpid(), RunID: who.RunID, Repo: who.Repo, Sha: who.Sha}
	// The admit lock guards scheduler files only: its holder is alive while its process is, whatever its containers do.
	return lock.Acquire(ctx, s.Dir, "admit", me, func(h lock.Holder) bool { return pidAlive(h.PID) }, note)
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

// reapTickets removes the tickets of waiters that are gone. Called with the admit lock held.
func (s Store) reapTickets() {
	for _, t := range s.tickets() {
		var h *lock.Holder
		if t.ok {
			h = &t.who
		}
		if lock.StaleReason(h, time.Now(), s.alive, t.age) != "" {
			_ = os.Remove(t.path)
		}
	}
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

func (s Store) start(who lock.Holder, place Place, ask, grant Pool) (*Handle, error) {
	if err := os.MkdirAll(s.leaseDir(), 0o755); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	who.Since = now
	id := newID()
	h := &Handle{
		s:    s,
		path: filepath.Join(s.leaseDir(), id+".json"),
		rec: record{
			Lease:  Lease{ID: id, Repo: who.Repo, Sha: who.Sha, Job: who.Job, Place: place, Ask: ask, Grant: grant, Weight: grant, Admitted: now},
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

// Register takes a lease without waiting: for observe mode, native runs and `idem lock`, which are counted but
// never delayed.
func (s Store) Register(who lock.Holder, place Place, want Pool) (*Handle, error) {
	return s.start(who, place, want, want)
}

// Leases lists the live leases, oldest first, and removes those whose holder is gone.
func (s Store) Leases() []Lease {
	es, _ := os.ReadDir(s.leaseDir())
	var out []Lease
	for _, e := range es {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(s.leaseDir(), e.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var r record
		var h *lock.Holder
		if json.Unmarshal(raw, &r) == nil && r.Holder.PID > 0 {
			h = &r.Holder
		}
		age := time.Duration(0)
		if st, err := os.Stat(path); err == nil {
			age = time.Since(st.ModTime())
		}
		if lock.StaleReason(h, time.Now(), s.alive, age) != "" {
			_ = os.Remove(path)
			continue
		}
		l := r.Lease
		if l.Ask == (Pool{}) && l.Grant == (Pool{}) {
			l.Ask, l.Grant = l.Weight, l.Weight // a lease from an idem older than grants has only a weight
		}
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Admitted.Before(out[j].Admitted) })
	return out
}

func (s Store) lastAdmitPath() string { return filepath.Join(s.Dir, "last-admit") }

func (s Store) lastAdmit() time.Time {
	st, err := os.Stat(s.lastAdmitPath())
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

// AdmitAs is Admit for a lease at place (a native run loads the host only). A decide that admits with a zero
// Grant admits for the whole ask.
func (s Store) AdmitAs(ctx context.Context, t *Ticket, place Place, ask Pool, decide func(Sample, []Lease) Decision, note func(string)) (*Handle, error) {
	if note == nil {
		note = func(string) {}
	}
	var lastKey string
	var lastNote time.Time
	wait := or(s.PollMin, DefaultPollMin)
	for {
		h, w, err := s.try(ctx, t, place, ask, decide)
		if err != nil {
			t.Cancel()
			return nil, err
		}
		if h != nil {
			return h, nil
		}
		if now := time.Now(); w.key != lastKey || now.Sub(lastNote) >= remindEvery {
			note(w.why)
			lastKey, lastNote = w.key, now
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			t.Cancel()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if wait *= 2; wait > or(s.PollMax, DefaultPollMax) {
			wait = or(s.PollMax, DefaultPollMax)
		}
	}
}

// waiting is why a job has no lease yet. key is what makes a new note worth printing: the kind of reason plus who
// holds the machine, not the numbers in the text.
type waiting struct{ why, key string }

// try is one pass under the admit lock: a lease, or the reason there is none yet.
func (s Store) try(ctx context.Context, t *Ticket, place Place, ask Pool, decide func(Sample, []Lease) Decision) (*Handle, waiting, error) {
	rel, err := s.lock(ctx, t.who, nil)
	if err != nil {
		return nil, waiting{}, err
	}
	defer rel()
	s.reapTickets()
	var ahead []ticketEntry
	mine := false
	for _, e := range s.tickets() {
		if e.id == t.ID {
			mine = true
			break
		}
		ahead = append(ahead, e)
	}
	if !mine {
		return nil, waiting{}, fmt.Errorf("ticket %s is gone from the queue", t.ID)
	}
	// note records why the job waits, and its floor, in its ticket, so `idem status` and `idem load` can say them; it
	// rewrites the file only when either changes. With no floor from a decision (a waiter behind another, or the
	// spacing) the ticket's first floor stands, capped again from the latest reading.
	note := func(w waiting, floor float64) (*Handle, waiting, error) {
		if floor <= 0 && s.CapFloor != nil {
			floor = s.firstFloor(t)
		}
		changed := false
		if floor > 0 && floor != t.floor {
			t.floor, changed = floor, true
		}
		if s.Decorate != nil {
			w.why = s.Decorate(w.why)
		}
		if w.why != t.why {
			t.why, changed = w.why, true
		}
		if changed {
			_ = writeAtomic(t.path, t.file())
		}
		return nil, w, nil
	}
	if len(ahead) > 0 {
		who := ahead[0].who
		sha := ""
		if who.Sha != "" {
			sha = " @ " + who.Sha[:min(len(who.Sha), 7)]
		}
		job := ""
		if who.Job != "" {
			job = " " + who.Job
		}
		why := fmt.Sprintf(QueuedPrefix+"%s%s%s (%s), position %d", orStr(who.Repo, "another run"), job, sha,
			time.Since(who.Since).Round(10*time.Second), len(ahead)+1)
		return note(waiting{why, fmt.Sprintf("%s|%s|%d", KindQueued, ahead[0].id, len(ahead))}, 0)
	}
	if since := time.Since(s.lastAdmit()); since < or(s.Spacing, DefaultSpacing) {
		why := "next in line; admissions are spaced " + or(s.Spacing, DefaultSpacing).String() + " apart"
		return note(waiting{why, "spacing"}, 0)
	}
	// What each lease measured is read before the machine is: a lease never reports use the sample does not show. A
	// young lease that starts using its cores while the sample is taken so still counts at its grant (design §4.8.3).
	before := s.Leases()
	var sm Sample
	if s.Sample != nil {
		// A partial sample (host read, Docker down) is still passed: Admission refuses on missing capacity and says so.
		// Bounded: a wedged docker must not hold the admit lock, and with it the whole queue, for limits.queue.
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		sm, _ = s.Sample(sctx)
		cancel()
		if err := ctx.Err(); err != nil {
			return nil, waiting{}, err // a sample that ended after the queue deadline must not admit
		}
	}
	leases := measuredBefore(s.Leases(), before)
	if err := ctx.Err(); err != nil {
		return nil, waiting{}, err // a lease check that ended after the queue deadline must not admit
	}
	d := decide(sm, leases)
	if !d.OK {
		ids := make([]string, 0, len(leases))
		for _, l := range leases {
			ids = append(ids, l.ID)
		}
		sort.Strings(ids)
		return note(waiting{d.Why, d.Kind + "|" + strings.Join(ids, ",")}, d.Floor)
	}
	grant := d.Grant
	if grant == (Pool{}) {
		grant = ask
	}
	h, err := s.start(t.who, place, ask, grant)
	if err != nil {
		return nil, waiting{}, err
	}
	_ = writeAtomic(s.lastAdmitPath(), []byte(h.rec.Lease.ID))
	_ = os.Remove(t.path)
	return h, waiting{}, nil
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
	Since                      time.Time
	// AskCPU is the CPU the job asks for and Floor the least it may start with, as last known.
	AskCPU, Floor float64
}

// Waiting lists the queued runs, first in line first, skipping tickets whose waiter is gone. It changes nothing.
func (s Store) Waiting() []Waiter {
	var out []Waiter
	for _, t := range s.tickets() {
		var h *lock.Holder
		if t.ok {
			h = &t.who
		}
		if lock.StaleReason(h, time.Now(), s.alive, t.age) != "" {
			continue
		}
		out = append(out, Waiter{Seq: t.seq, Repo: t.who.Repo, Sha: t.who.Sha, RunID: t.who.RunID, Job: t.who.Job, Why: t.f.Why,
			Place: t.f.Place, Since: t.who.Since, AskCPU: t.f.Ask.CPU, Floor: t.f.Floor})
	}
	return out
}
