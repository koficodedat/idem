package load

import (
	"context"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/sample"
	"github.com/koficodedat/idem/internal/sched"
)

// Shared is one machine poll for all the runs of a process. A sync run has one monitor and samples the machine
// (Docker included) every DefaultPoll; a hub runs up to six at once, and six monitors would ask Docker six times as
// often for the same answer. A monitor with Shared set does not poll for itself: it attaches to this poll, which reads the
// machine once per Every while any run is attached and hands the reading to each of them, and it stops when the last
// has left. Waiters ask for a reading through Sample, which answers from a recent one and coalesces concurrent asks.
//
// The zero value is not usable: make one with NewShared. Safe for concurrent use.
type Shared struct {
	// Every is the poll interval; default DefaultPoll.
	Every time.Duration
	// MaxAge is how old a reading may be and still answer Sample and Containers; default 1 s. A waiter that decides on
	// a reading wants the machine as it is now, so this is much shorter than Every.
	MaxAge time.Duration
	// Readings is the newest whole reading, which every attached monitor's scheduler store keeps and reads
	// (sched.Store.Readings): set it as each run's store Readings.
	Readings *sched.Readings

	take  func(context.Context) (sched.Sample, error)
	stats func(context.Context) ([]sample.RunStat, error)

	mu     sync.Mutex
	subs   map[chan sharedReading]struct{}
	cancel context.CancelFunc
	done   chan struct{}
	latest sharedReading // the poll's newest
	have   bool
	// own is the newest whole sample a waiter read for itself, when the poll's was too old.
	own     sched.Sample
	ownAt   time.Time
	haveOwn bool

	direct sync.Mutex // one direct read at a time: the others find its answer
}

// sharedReading is what one poll read. err is Take's: a partial sample is kept and passed on, as a run's own poll does.
type sharedReading struct {
	sm       sched.Sample
	err      error
	stats    []sample.RunStat
	statsErr error
	at       time.Time
}

// NewShared makes a shared poll over take (the machine) and stats (the containers).
func NewShared(take func(context.Context) (sched.Sample, error), stats func(context.Context) ([]sample.RunStat, error)) *Shared {
	return &Shared{take: take, stats: stats, Readings: &sched.Readings{}, subs: map[chan sharedReading]struct{}{}}
}

func (s *Shared) every() time.Duration {
	if s.Every > 0 {
		return s.Every
	}
	return DefaultPoll
}

func (s *Shared) maxAge() time.Duration {
	if s.MaxAge > 0 {
		return s.MaxAge
	}
	return time.Second
}

// attach joins the poll and returns the channel its readings arrive on (one is kept: a slow monitor skips ahead to the
// newest). The newest reading, if one is recent, is on it already. The first to attach starts the poll.
func (s *Shared) attach() chan sharedReading {
	ch := make(chan sharedReading, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs[ch] = struct{}{}
	if s.have && time.Since(s.latest.at) <= s.every() {
		ch <- s.latest
	}
	if s.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.cancel, s.done = cancel, make(chan struct{})
		go s.run(ctx, s.done)
	}
	return ch
}

// detach leaves the poll. The last one to leave stops it, and waits for a read in flight to end.
func (s *Shared) detach(ch chan sharedReading) {
	s.mu.Lock()
	delete(s.subs, ch)
	var done chan struct{}
	if len(s.subs) == 0 && s.cancel != nil {
		s.cancel()
		done = s.done
		s.cancel, s.done = nil, nil
	}
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (s *Shared) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	// A run that attached to a poll with a recent reading has it already; read now only when there is none.
	s.mu.Lock()
	recent := s.have && time.Since(s.latest.at) <= s.every()
	wait := s.every() - time.Since(s.latest.at)
	s.mu.Unlock()
	if !recent {
		s.poll(ctx)
	} else if wait > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			s.poll(ctx)
		}
	}
	t := time.NewTicker(s.every())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.poll(ctx)
		}
	}
}

// poll reads the machine and the containers and hands the reading to every attached monitor.
func (s *Shared) poll(ctx context.Context) {
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r := sharedReading{}
	if s.take != nil {
		r.sm, r.err = s.take(rctx)
	}
	if s.stats != nil {
		r.stats, r.statsErr = s.stats(rctx)
	}
	r.at = time.Now()
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	s.latest, s.have = r, true
	for ch := range s.subs {
		select { // keep only the newest
		case <-ch:
		default:
		}
		ch <- r
	}
	s.mu.Unlock()
}

// Sample is a reading of the machine for a waiter: the poll's newest when it is at most MaxAge old, else a new one.
// Waiters that ask together cause one read between them.
func (s *Shared) Sample(ctx context.Context) (sched.Sample, error) {
	if sm, ok := s.recent(); ok {
		return sm, nil
	}
	s.direct.Lock()
	defer s.direct.Unlock()
	if sm, ok := s.recent(); ok { // another waiter read while this one waited its turn
		return sm, nil
	}
	if s.take == nil {
		return sched.Sample{}, nil
	}
	sm, err := s.take(ctx)
	if err == nil {
		s.mu.Lock()
		s.own, s.ownAt, s.haveOwn = sm, time.Now(), true
		s.mu.Unlock()
	}
	return sm, err
}

// recent is the newest whole machine reading, the poll's or a waiter's own, when it is within MaxAge.
func (s *Shared) recent() (sched.Sample, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var best sched.Sample
	var bestAt time.Time
	if s.have && s.latest.err == nil {
		best, bestAt = s.latest.sm, s.latest.at
	}
	if s.haveOwn && s.ownAt.After(bestAt) {
		best, bestAt = s.own, s.ownAt
	}
	if !bestAt.IsZero() && time.Since(bestAt) <= s.maxAge() {
		return best, true
	}
	return sched.Sample{}, false
}

// Containers is what the containers use, from the poll when it is at most MaxAge old, else read now.
func (s *Shared) Containers(ctx context.Context) ([]sample.RunStat, error) {
	s.mu.Lock()
	if s.have && s.latest.statsErr == nil && time.Since(s.latest.at) <= s.maxAge() {
		out := s.latest.stats
		s.mu.Unlock()
		return out, nil
	}
	s.mu.Unlock()
	if s.stats == nil {
		return nil, nil
	}
	return s.stats(ctx)
}
