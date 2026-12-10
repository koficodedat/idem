package api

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
}
