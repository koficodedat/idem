package core

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// PendingTTL is how long a pending post is kept. Final posts never expire: they wait for a push that lands.
const PendingTTL = 24 * time.Hour

// Backoff is the wait after the given number of failed attempts: 5s, 15s, 60s, then every 5 minutes.
func Backoff(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return 5 * time.Second
	case attempts == 2:
		return 15 * time.Second
	case attempts == 3:
		return time.Minute
	}
	return 5 * time.Minute
}

// Outbox keeps statuses as files until GitHub takes them. The sha of a pushed commit is often not on GitHub yet when
// the run is accepted, so a post fails with 422 and is retried.
//
// Rules:
//   - An entry id is built from the run, the kind and the remote, so writing a post twice writes one file.
//   - Per run and status line, a later kind replaces an earlier one that was not delivered (queued, running, final).
//     A delivered entry stays on disk until its run is done, so a restart can tell "posted" from "never written".
//   - A pending entry expires after PendingTTL. A final entry never does.
type Outbox struct {
	// OnDelivered is called once for each entry GitHub accepted, after the entry is marked delivered.
	OnDelivered func(api.OutboxEntry)

	store  Store
	poster Poster
	clock  Clock
	mu     sync.Mutex // guards read-modify-write of entry files
	flush  sync.Mutex // one Flush at a time
	wake   chan struct{}
}

// NewOutbox returns an outbox over the store.
func NewOutbox(s Store, p Poster, c Clock) *Outbox {
	return &Outbox{store: s, poster: p, clock: c, wake: make(chan struct{}, 1)}
}

// Wake receives a value when there may be work: an entry was added or made due.
func (o *Outbox) Wake() <-chan struct{} { return o.wake }

func (o *Outbox) notify() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// sameLine reports whether two entries are the same status line of the same run.
func sameLine(a, b api.OutboxEntry) bool { return a.RunID == b.RunID && a.Key() == b.Key() }

// Enqueue writes an entry that is due now. It does nothing when the id exists or a later kind of the same line
// exists.
func (o *Outbox) Enqueue(e api.OutboxEntry) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	existing, err := o.store.ListOutbox()
	if err != nil {
		return err
	}
	for _, x := range existing {
		if x.ID == e.ID || sameLine(x, e) && x.Kind.Rank() >= e.Kind.Rank() {
			return nil
		}
	}
	now := o.clock.Now()
	e.Created, e.Due = now, now
	if !e.Final() {
		e.Expires = now.Add(PendingTTL)
	}
	if err := o.store.PutOutbox(e); err != nil {
		return err
	}
	for _, x := range existing {
		if sameLine(x, e) && !x.Delivered && x.Kind.Rank() < e.Kind.Rank() {
			if err := o.store.DeleteOutbox(x.ID); err != nil {
				return err
			}
		}
	}
	o.notify()
	return nil
}

// Nudge makes every undelivered entry of the sha due now. The hub calls it when the push lands.
func (o *Outbox) Nudge(sha string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	es, err := o.store.ListOutbox()
	if err != nil {
		return err
	}
	now := o.clock.Now()
	for _, e := range es {
		if e.Sha == sha && !e.Delivered && e.Due.After(now) {
			e.Due = now
			if err := o.store.PutOutbox(e); err != nil {
				return err
			}
		}
	}
	o.notify()
	return nil
}

// Backlog counts the entries not yet delivered.
func (o *Outbox) Backlog() (int, error) {
	es, err := o.store.ListOutbox()
	n := 0
	for _, e := range es {
		if !e.Delivered {
			n++
		}
	}
	return n, err
}

// Flush tries every due entry once, oldest first, and returns when the next try is due (zero when none is waiting).
// It stops with the context's error when the context ends.
func (o *Outbox) Flush(ctx context.Context) (time.Time, error) {
	o.flush.Lock()
	defer o.flush.Unlock()
	entries, err := o.undelivered()
	if err != nil {
		return time.Time{}, err
	}
	var next time.Time
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return next, err
		}
		due, err := o.visit(ctx, e)
		if err != nil {
			return next, err
		}
		next = earliest(next, due)
	}
	return next, nil
}

// undelivered lists the entries still to send, oldest first. An entry that a later kind of its line replaced (a crash
// can leave both) is removed.
func (o *Outbox) undelivered() ([]api.OutboxEntry, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	all, err := o.store.ListOutbox()
	if err != nil {
		return nil, err
	}
	var out []api.OutboxEntry
	for _, e := range all {
		if e.Delivered {
			continue
		}
		if replacedBy(e, all) {
			if err := o.store.DeleteOutbox(e.ID); err != nil {
				return nil, err
			}
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func replacedBy(e api.OutboxEntry, all []api.OutboxEntry) bool {
	for _, x := range all {
		if sameLine(x, e) && x.Kind.Rank() > e.Kind.Rank() {
			return true
		}
	}
	return false
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// visit drops an expired entry, skips one that is not due, or tries it. It returns when the entry wants another try.
func (o *Outbox) visit(ctx context.Context, e api.OutboxEntry) (time.Time, error) {
	now := o.clock.Now()
	if !e.Final() && !e.Expires.IsZero() && !now.Before(e.Expires) {
		o.mu.Lock()
		defer o.mu.Unlock()
		return time.Time{}, o.store.DeleteOutbox(e.ID)
	}
	if e.Due.After(now) {
		return e.Due, nil
	}
	status, perr := o.poster.Post(ctx, e)
	if perr != nil && ctx.Err() != nil {
		return time.Time{}, ctx.Err()
	}
	return o.record(e.ID, status, perr)
}

// record stores the answer to an attempt. An entry that was replaced while the post was in flight is left alone.
func (o *Outbox) record(id string, status int, perr error) (time.Time, error) {
	o.mu.Lock()
	cur, ok, err := o.store.GetOutbox(id)
	if err != nil || !ok {
		o.mu.Unlock()
		return time.Time{}, err
	}
	now := o.clock.Now()
	cur.Attempts++
	cur.LastStatus = status
	delivered := perr == nil && status >= 200 && status < 300
	switch {
	case delivered:
		cur.Delivered, cur.DeliveredAt, cur.LastError = true, now, ""
	case perr != nil:
		cur.LastError = perr.Error()
	default:
		cur.LastError = fmt.Sprintf("HTTP %d", status)
	}
	if !delivered {
		cur.Due = now.Add(Backoff(cur.Attempts))
	}
	err = o.store.PutOutbox(cur)
	o.mu.Unlock()
	if err != nil {
		return time.Time{}, err
	}
	if !delivered {
		return cur.Due, nil
	}
	if o.OnDelivered != nil {
		o.OnDelivered(cur)
	}
	return time.Time{}, nil
}
