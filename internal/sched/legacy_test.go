package sched

import "github.com/koficodedat/idem/internal/lock"

// Register takes a lease without waiting, written as 0.3 wrote one: its ask, grant and weight are want and it records
// no lane. idem 0.4 writes no such lease; the tests use this to stand in for an older idem's, which a 0.4 reader still
// counts.
func (s Store) Register(who lock.Holder, place Place, want Pool) (*Handle, error) {
	return s.start(who, Lease{Place: place, Ask: want, Grant: want, Weight: want})
}
