// Package api holds the wire and disk types of the idem hub (plan 2.2).
//
// These types are written to the hub's state directory and, later, sent over its socket. They are versioned: Proto is
// 1. Rules that keep them stable:
//
//   - Never rename or remove a JSON key. Add new keys with omitempty.
//   - Readers ignore keys they do not know, so a newer hub's files load in an older one.
//   - A change of meaning needs a new Proto major.
//
// Times are UTC wall-clock time for display and ordering. Nothing here measures a duration.
package api

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Proto is the protocol and file-format major version.
const Proto = 1

// State is where a run is in its life: queued, preparing, running, posting, done.
type State string

const (
	StateQueued    State = "queued"    // accepted, waiting for a slot
	StatePreparing State = "preparing" // dispatched; the worker is getting ready (pull image, export source)
	StateRunning   State = "running"   // jobs are running
	StatePosting   State = "posting"   // the outcome is decided; the final status is in the outbox
	StateDone      State = "done"      // the final status was delivered. Nothing changes a done run.
)

// Terminal reports whether no further change is allowed.
func (s State) Terminal() bool { return s == StateDone }

// Active reports whether a worker holds the run (it counts against the concurrency cap).
func (s State) Active() bool { return s == StatePreparing || s == StateRunning }

// Outcome is how a run ended. It is empty until the run reaches posting.
type Outcome string

const (
	OutcomeNone       Outcome = ""
	OutcomePass       Outcome = "pass"
	OutcomeFailure    Outcome = "failure"    // a job failed by itself
	OutcomeNotTested  Outcome = "not-tested" // no verdict, even after the requeue
	OutcomeError      Outcome = "error"      // a precondition failed, or the hub gave up (restarted too often)
	OutcomeCancelled  Outcome = "cancelled"  // by the owner, or the branch was deleted
	OutcomeSuperseded Outcome = "superseded" // a newer push of the branch replaced it
)

// Class is a scheduling class.
type Class string

const (
	ClassHeld   Class = "held"   // someone waits on the push (default branch); goes first
	ClassReuse  Class = "reuse"  // a pass record covers the tree; only live jobs run
	ClassNormal Class = "normal" //
)

// SourceKind says where a worker finds the commit.
type SourceKind string

const (
	SourceLocalRepo SourceKind = "local-repo" // Path is the git common dir on this machine
	SourceGitRemote SourceKind = "git-remote" // reserved for remote workers; URL is set
)

// Source is a tagged union: Kind picks which fields mean something.
type Source struct {
	Kind SourceKind `json:"kind"`
	Path string     `json:"path,omitempty"`
	URL  string     `json:"url,omitempty"`
	Sha  string     `json:"sha,omitempty"`
}

// GitHubRemote names a git remote that points at GitHub. Statuses go to Owner/Name.
type GitHubRemote struct {
	Remote string `json:"remote"`
	Owner  string `json:"owner"`
	Name   string `json:"name"`
}

// Slug is "owner/name".
func (g GitHubRemote) Slug() string { return g.Owner + "/" + g.Name }

// RepoRef identifies a repository. CommonDir is the identity: two worktrees of one repo share it.
type RepoRef struct {
	CommonDir string         `json:"common_dir"`
	MainDir   string         `json:"main_dir,omitempty"`
	Name      string         `json:"name,omitempty"` // display name
	GitHub    []GitHubRemote `json:"github,omitempty"`
}

// Run is one gated commit. One JSON file per run: runs/<ID>.json.
//
// Policy decides every state change; see internal/hub/policy. Fields after PinRef are filled by the hub, not the
// client.
type Run struct {
	ID            string    `json:"id"`    // "r-20261208-141502-3f1c2ab"
	Proto         int       `json:"proto"` // 1
	Repo          RepoRef   `json:"repo"`
	Sha           string    `json:"sha"`
	Tree          string    `json:"tree"`
	Ref           string    `json:"ref"`                      // refs/heads/feature-x as pushed
	Remotes       []string  `json:"remotes,omitempty"`        // remotes the sha was pushed to; statuses go to each GitHub one
	Ranges        []string  `json:"ranges,omitempty"`         // secrets-scan ranges, as the sync path uses them
	Class         Class     `json:"class"`                    //
	DefaultBranch bool      `json:"default_branch,omitempty"` // Ref is the repo's default branch: never superseded
	State         State     `json:"state"`
	Outcome       Outcome   `json:"outcome,omitempty"`
	Submitted     time.Time `json:"submitted"`
	Source        Source    `json:"source"`
	PinRef        string    `json:"pin_ref,omitempty"` // refs/idem/hub/<run-id>

	Attempt      int       `json:"attempt,omitempty"`       // requeues after a not-tested verdict
	Requeued     []string  `json:"requeued,omitempty"`      // the verdict reasons already requeued once
	Restarts     int       `json:"restarts,omitempty"`      // times the hub died while this run was active
	AttachedTo   string    `json:"attached_to,omitempty"`   // ID of the run with the same tree whose result this run takes
	SupersededBy string    `json:"superseded_by,omitempty"` // sha of the newer push
	Reason       string    `json:"reason,omitempty"`        // machine reason for not-tested and error
	Detail       string    `json:"detail,omitempty"`        // the text after "idem/1 tree=<tree> " in the final status
	Started      time.Time `json:"started,omitzero"`        // first time the run reached running
	Ended        time.Time `json:"ended,omitzero"`          // when the outcome was decided

	// HeavyAt is when the run was last given the heavy lane. The repo whose newest HeavyAt is oldest goes next (plan
	// 4.2). Only a hub with `policy: fair` sets it.
	HeavyAt time.Time `json:"heavy_at,omitzero"`
	// ETAMs is the expected time to a verdict, in milliseconds, that the hub first showed for the run, and ETAAt is
	// when it showed it. Zero when it showed "wait unknown". `idem report` compares it with what happened.
	ETAMs int64     `json:"eta_ms,omitempty"`
	ETAAt time.Time `json:"eta_at,omitzero"`

	// LogDir is the directory the worker writes the run's job logs to (<git common dir>/idem/logs/<sha>/<id>), once
	// the worker knows it. The run page and `idem watch` read the logs from it. A later attempt replaces it.
	LogDir string `json:"log_dir,omitempty"`
}

// Branch returns the branch name of Ref, or "" when Ref is not a branch.
func (r Run) Branch() string {
	const prefix = "refs/heads/"
	if !strings.HasPrefix(r.Ref, prefix) {
		return ""
	}
	return r.Ref[len(prefix):]
}

// DecodeRun parses a run file. Unknown keys are ignored. A file without an id is not a run.
func DecodeRun(b []byte) (Run, error) {
	var r Run
	if err := json.Unmarshal(b, &r); err != nil {
		return Run{}, err
	}
	if r.ID == "" {
		return Run{}, errors.New("run has no id")
	}
	return r, nil
}
