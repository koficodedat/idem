package api

import (
	"encoding/json"
	"errors"
	"time"
)

// EventKind names a line of a run's event log.
type EventKind string

const (
	EventState EventKind = "state" // the run changed State or Outcome
	EventJob   EventKind = "job"   // a worker reported progress
	EventPost  EventKind = "post"  // a status was delivered
	EventNote  EventKind = "note"  // anything else a person should read
)

// Event is one line of events/<run-id>.jsonl, append-only.
type Event struct {
	Time    time.Time `json:"time"`
	RunID   string    `json:"run_id"`
	Kind    EventKind `json:"kind"`
	State   State     `json:"state,omitempty"`
	Outcome Outcome   `json:"outcome,omitempty"`
	Text    string    `json:"text,omitempty"`
}

// PostState is a GitHub commit-status state.
type PostState string

const (
	PostPending PostState = "pending"
	PostSuccess PostState = "success"
	PostFailure PostState = "failure"
	PostError   PostState = "error"
)

// PostKind orders the posts of one run. A later kind replaces an earlier one that was not delivered yet.
type PostKind string

const (
	PostQueued  PostKind = "queued"
	PostRunning PostKind = "running"
	PostFinal   PostKind = "final"
)

// Rank orders kinds: queued, then running, then final.
func (k PostKind) Rank() int {
	switch k {
	case PostQueued:
		return 0
	case PostRunning:
		return 1
	}
	return 2
}

// OutboxEntry is one status not yet delivered: outbox/<ID>.json. The ID is built from the run, the kind and the
// remote, so writing the same post twice (after a crash) writes one file.
//
// Delivered entries stay on disk until the run is done, so a restart can tell "posted" from "never written". A final
// entry retired by a newer run is kept the same way, marked delivered with LastError "replaced by a newer run", so
// its run can still end.
type OutboxEntry struct {
	ID    string    `json:"id"`
	RunID string    `json:"run_id"`
	Kind  PostKind  `json:"kind"`
	Sha   string    `json:"sha"`
	Tree  string    `json:"tree,omitempty"`
	Owner string    `json:"owner,omitempty"`
	Repo  string    `json:"repo,omitempty"`
	State PostState `json:"state"`
	Text  string    `json:"text,omitempty"` // what follows "idem/1 tree=<tree> " in the description

	// TargetURL is the run page's link for the status (hub.yml: page). Empty when the page is off.
	TargetURL string `json:"target_url,omitempty"`

	// Seq numbers the posts of one kind and run that say something new (a place changed, a job started). 0 is the
	// first. A higher Seq replaces a lower one that was not delivered yet. It is part of the id when it is not 0.
	Seq int `json:"seq,omitempty"`

	// RunAt is the run's submit time. When one sha has several runs (it was pushed again), the newest run's posts
	// win: an older run's undelivered post is retired instead of landing after a newer result.
	RunAt time.Time `json:"run_at,omitzero"`

	// Clone is the git common dir of the run's repository. Two clones of one GitHub repo have separate runs of the
	// same sha; only runs of one clone retire each other's posts.
	Clone string `json:"clone,omitempty"`

	Created     time.Time `json:"created,omitzero"`
	Due         time.Time `json:"due,omitzero"`     // earliest next attempt
	Expires     time.Time `json:"expires,omitzero"` // zero for final posts: they never expire
	Attempts    int       `json:"attempts,omitempty"`
	LastStatus  int       `json:"last_status,omitempty"` // HTTP status of the last attempt, 0 if none came back
	LastError   string    `json:"last_error,omitempty"`
	Delivered   bool      `json:"delivered,omitempty"`
	DeliveredAt time.Time `json:"delivered_at,omitzero"`
}

// Final reports whether this is a run's last post.
func (e OutboxEntry) Final() bool { return e.Kind == PostFinal }

// Key names what a post is about. Two entries with one key are about the same status line.
func (e OutboxEntry) Key() string { return e.Sha + "|" + e.Owner + "/" + e.Repo }

// DecodeOutboxEntry parses an outbox file. Unknown keys are ignored.
func DecodeOutboxEntry(b []byte) (OutboxEntry, error) {
	var e OutboxEntry
	if err := json.Unmarshal(b, &e); err != nil {
		return OutboxEntry{}, err
	}
	if e.ID == "" {
		return OutboxEntry{}, errors.New("outbox entry has no id")
	}
	return e, nil
}

// VerdictKind is what a worker says about a run.
type VerdictKind string

const (
	VerdictPass      VerdictKind = "pass"
	VerdictFailure   VerdictKind = "failure"    // a job failed by itself
	VerdictNotTested VerdictKind = "not-tested" // the machine could not give a verdict; worth one retry per reason
	VerdictError     VerdictKind = "error"      // a precondition a retry cannot change
)

// The reasons of a not-tested verdict that mean Docker did not answer. The engine treats a verdict with one of them as
// proof that Docker is down, and stops dispatching until Docker answers again (pause.go).
const (
	ReasonDocker     = "docker"      // Docker could not start a job's container, or lost it while the job ran
	ReasonDockerDown = "docker-down" // Docker did not answer when the run began
)

// Verdict is a worker's answer. Detail is the text for the final status.
type Verdict struct {
	Kind   VerdictKind `json:"kind"`
	Reason string      `json:"reason,omitempty"` // short machine key: "timeout", "docker-down", ...
	Detail string      `json:"detail,omitempty"`
}
