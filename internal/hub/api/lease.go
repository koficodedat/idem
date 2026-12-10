package api

import "time"

// Leases (plan 4.1 and 12.1, slice 3). A host command that is not a hub run (`idem lock`, `idem run --native`) asks
// the hub for a lease over the socket. The lease lives while the connection that asked for it does: when the process
// dies or hangs up the lease is gone at once, so there is no pid to go stale.
//
//	POST /v1/leases   body LeaseRequest; the answer is a text/event-stream that stays open for the life of the lease.
//	                  Frames: `queued` (data: Lease) while a heavy lease waits for its turn, then `granted` (data:
//	                  Lease). After `granted` the hub sends nothing more; the client closes the connection to give the
//	                  lease back.
//	GET  /v1/leases   LeaseList.

// LeaseClass is the lane a lease asks for.
type LeaseClass string

const (
	LeaseHeavy LeaseClass = "heavy" // takes a turn on the heavy lane, in the same order as the hub's heavy jobs
	LeaseLight LeaseClass = "light" // waits for nothing at the hub; the hub only records it
)

// Lease states.
const (
	LeaseQueued  = "queued"
	LeaseGranted = "granted"
)

// Frame names of the lease stream.
const (
	LeaseQueuedEvent  = "queued"
	LeaseGrantedEvent = "granted"
	// LeaseEndEvent says the hub lets go of the lease (a hub that drains could send it). A client that sees it asks again.
	LeaseEndEvent = "end"
)

// LeaseRequest is the holder's own account of itself. The hub does not trust it for anything but display and order:
// a stray script that writes to the socket can only hold a lease, as it could hold a lock file.
type LeaseRequest struct {
	// Command says what holds the lease, for people: the lock name and the program's base name. Never its arguments,
	// which may carry secrets.
	Command string     `json:"command"`
	Cwd     string     `json:"cwd"` // absolute; the hub reads the repo from it
	Class   LeaseClass `json:"class"`
	Mem     int64      `json:"mem,omitempty"` // bytes the holder expects to use
	PID     int        `json:"pid,omitempty"`
	Version string     `json:"version,omitempty"` // the holder's idem version, logged for every lease
}

// Lease is one lease as the hub holds it.
type Lease struct {
	ID      string     `json:"id"`
	Command string     `json:"command"`
	Cwd     string     `json:"cwd"`
	Repo    string     `json:"repo,omitempty"`     // display name of the repo of Cwd
	RepoDir string     `json:"repo_dir,omitempty"` // its git common dir: the fair-share identity
	Class   LeaseClass `json:"class"`
	Mem     int64      `json:"mem,omitempty"`
	PID     int        `json:"pid,omitempty"`
	Version string     `json:"version,omitempty"`
	State   string     `json:"state"`
	Place   int        `json:"place,omitempty"` // for a queued lease: 1 is the next turn
	Asked   time.Time  `json:"asked"`
	Granted time.Time  `json:"granted,omitzero"`
}

// LeaseSeen counts the leases the hub has granted to one idem version since it started.
type LeaseSeen struct {
	Version string    `json:"version"`
	Count   int       `json:"count"`
	Last    time.Time `json:"last"`
}

// LeaseList answers GET /v1/leases: the leases held or waiting now, and who asked since the hub started.
type LeaseList struct {
	Proto  int         `json:"proto"`
	Hub    string      `json:"hub,omitempty"` // the hub's idem version
	Leases []Lease     `json:"leases"`
	Seen   []LeaseSeen `json:"seen,omitempty"`
	Since  time.Time   `json:"since,omitzero"` // when the counts in Seen began
}
