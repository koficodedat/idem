package api

import "fmt"

// SubmitRequest is the body of POST /v1/runs. The hub trusts only the repo path and the sha: it finds the common
// dir, the tree and the GitHub remotes itself (plan 9).
type SubmitRequest struct {
	RepoPath      string   `json:"repo_path"` // a checkout of the repo, absolute
	Sha           string   `json:"sha"`       // 40 hex characters (64 for sha256 repos)
	Ref           string   `json:"ref"`       // refs/heads/<branch> as pushed
	Remotes       []string `json:"remotes,omitempty"`
	Ranges        []string `json:"ranges,omitempty"`
	Class         Class    `json:"class,omitempty"` // held or normal; empty is normal
	DefaultBranch bool     `json:"default_branch,omitempty"`
}

// SubmitResponse answers POST /v1/runs. Duplicate is true when the sha already had a live run.
type SubmitResponse struct {
	Run       Run  `json:"run"`
	Duplicate bool `json:"duplicate,omitempty"`
	Position  int  `json:"position,omitempty"` // 1-based place among the queued runs; 0 when the run is not queued

	// Warning is set when the run is on disk and pinned but a later step failed (for example writing its queued
	// status). The push is gated; the hub repairs the rest on its next pass.
	Warning string `json:"warning,omitempty"`

	// Pause is set while the hub starts no runs (Docker down, disk low) and the run waits for it. A held push says so,
	// because nothing else would happen on screen for as long as the outage lasts.
	Pause *Pause `json:"pause,omitempty"`
}

// LandedRequest is the body of POST /v1/landed: the push of Sha reached GitHub, so waiting posts may go.
type LandedRequest struct {
	Sha    string `json:"sha"`
	Remote string `json:"remote,omitempty"` // the remote whose tracking ref moved; informational
}

// BranchDeletedRequest is the body of POST /v1/branch-deleted.
type BranchDeletedRequest struct {
	RepoPath string `json:"repo_path"`
	Ref      string `json:"ref"`
}

// Queue answers GET /v1/queue: the runs that hold a slot, then the waiting runs in the order they will start.
type Queue struct {
	Proto   int   `json:"proto"`
	Running []Run `json:"running"`
	Queued  []Run `json:"queued"`
	Outbox  int   `json:"outbox"`

	// Place is each waiting run's place in line for the heavy lane, 1 for the next, by run id. It counts the working
	// runs that already wait for their turn. Absent from a hub that does not send it: use the index in Queued then.
	Place map[string]int `json:"place,omitempty"`
	// WaitMs is the expected time to a verdict of the runs whose wait is known, by run id (plan 4.7). A run that is
	// not in the map has "wait unknown".
	WaitMs map[string]int64 `json:"wait_ms,omitempty"`
	// Pause is set while the hub starts no runs (Docker down, disk low). Every waiting run is queued for that reason.
	Pause *Pause `json:"pause,omitempty"`
}

// ErrorBody is what the hub sends with any non-2xx answer.
type ErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"` // "refused" (the input cannot be a run), "draining", "unknown-run", "bad-request"
}

// Error codes of ErrorBody.
const (
	CodeRefused    = "refused"
	CodeDraining   = "draining"
	CodeUnknownRun = "unknown-run"
	CodeBadRequest = "bad-request"
	CodeBusy       = "busy" // the hub holds as many leases as it takes
)

// Refusal is an error that says a submission cannot become a run, and why. The hook turns it into exit 2 with the
// reason on screen. A resolver or validator returns it for what a person can fix; any other error is the hub's.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return r.Reason }

// Refuse builds a Refusal from a format.
func Refuse(format string, args ...any) *Refusal {
	return &Refusal{Reason: fmt.Sprintf(format, args...)}
}
