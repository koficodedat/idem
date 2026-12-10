package api

import "time"

// Check is one self-check the hub reports in hello (Docker reachable, token readable, disk free).
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Hello answers GET /v1/hello. A client accepts any hub with the same Proto.
type Hello struct {
	Proto   int     `json:"proto"`
	Version string  `json:"version"`          // the hub's idem version
	Binary  string  `json:"binary,omitempty"` // the hub's executable path
	PID     int     `json:"pid"`
	Checks  []Check `json:"checks,omitempty"`
	// PageURL is the origin of the run page ("http://127.0.0.1:7717"), empty when the page is not bound: off in
	// hub.yml, its port taken, or its token not written. PageToken says the page asks for a token, which is in the
	// state directory's page-token file, never here.
	PageURL   string `json:"page_url,omitempty"`
	PageToken bool   `json:"page_token,omitempty"`
}

// Health answers GET /v1/health: counts an operator reads to see whether the hub is stuck.
type Health struct {
	Proto      int `json:"proto"`
	Queued     int `json:"queued"`
	Active     int `json:"active"`  // preparing or running
	Posting    int `json:"posting"` // outcome decided, final status not delivered
	Outbox     int `json:"outbox"`  // entries not delivered
	Goroutines int `json:"goroutines,omitempty"`
	FDs        int `json:"fds,omitempty"` // open file descriptors, when the platform can say
	// Pause is set while the hub starts no runs because Docker does not answer or the disk is low.
	Pause *Pause `json:"pause,omitempty"`
	// HealthUnknown is set while the hub cannot tell whether Docker and the disk are well: the last reading did not come
	// in time, or a volume did not answer. The pause stays as it was meanwhile.
	HealthUnknown bool `json:"health_unknown,omitempty"`
}

// PauseCause is why the hub stopped starting runs.
type PauseCause string

// The causes. Docker comes first when both hold.
const (
	PauseDocker PauseCause = "docker" // Docker has not answered twice in a row, or a run found it gone
	PauseDisk   PauseCause = "disk"   // the state or git volume has less free space than min-free-gib
)

// Pause says that the hub holds its queue and why. Queued runs stay on disk and start by themselves when the cause
// clears.
type Pause struct {
	Cause PauseCause `json:"cause"`
	// Text is the reason in the words a status uses: "Docker is not answering", "low disk (1.4 GiB free)". The free space
	// is the figure from when the pause began.
	Text  string    `json:"text"`
	Since time.Time `json:"since"`
}
