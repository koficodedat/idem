package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// LeaseStream is an open lease. The lease lasts while the stream does: Close, or the death of the process, gives it
// back (plan 12.1, slice 3).
type LeaseStream struct {
	resp   *http.Response
	sc     *bufio.Scanner
	cancel context.CancelFunc
}

// OpenLease asks the hub for a lease. It returns once the hub has accepted the request; read Next for `queued` and
// `granted`. The hub must answer the request itself within the call timeout. After that the stream has no time limit:
// ctx or Close ends it. A refusal is a *StatusError.
func (c *Client) OpenLease(ctx context.Context, req api.LeaseRequest) (*LeaseStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	hr, err := request(ctx, "POST", "/v1/leases", req)
	if err != nil {
		cancel()
		return nil, err
	}
	// http.Client has no timeout of its own, so a hub that takes the request and never answers is cut off here.
	guard := time.AfterFunc(c.o.callTimeout(), cancel)
	resp, err := c.http.Do(hr)
	if !guard.Stop() && err == nil {
		resp.Body.Close()
		err = context.DeadlineExceeded
	}
	if err != nil {
		cancel()
		return nil, fmt.Errorf("hub POST /v1/leases: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		defer cancel()
		defer resp.Body.Close()
		return nil, statusError(resp)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 4096), maxFrame)
	return &LeaseStream{resp: resp, sc: sc, cancel: cancel}, nil
}

// ErrLeaseEnded says the hub closed the stream: it restarted, or it drained and stopped.
var ErrLeaseEnded = errors.New("the hub ended the lease stream")

// Next waits for the next frame: its name (api.LeaseQueuedEvent or api.LeaseGrantedEvent) and the lease. It returns
// ErrLeaseEnded when the hub closes the stream, and ctx's error when the stream was cancelled.
func (s *LeaseStream) Next() (string, api.Lease, error) {
	name, data := "", ""
	for s.sc.Scan() {
		line := s.sc.Text()
		switch {
		case line == "":
			if data == "" {
				continue
			}
			var l api.Lease
			if err := json.Unmarshal([]byte(data), &l); err != nil {
				return "", api.Lease{}, fmt.Errorf("bad lease frame from the hub: %w", err)
			}
			return name, l, nil
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		}
	}
	if err := s.sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return "", api.Lease{}, err
	}
	return "", api.Lease{}, ErrLeaseEnded
}

// Close gives the lease back: it closes the connection, and the hub frees the lease when it sees that. Safe to call
// more than once.
func (s *LeaseStream) Close() {
	s.cancel()
	_ = s.resp.Body.Close()
}

// Leases lists the leases the hub holds and who has asked since it started.
func (c *Client) Leases(ctx context.Context) (api.LeaseList, error) {
	var out api.LeaseList
	err := c.call(ctx, "GET", "/v1/leases", nil, &out)
	return out, err
}
