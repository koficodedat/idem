package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/koficodedat/idem/internal/hub/api"
)

// maxFrame bounds one event line. Events are short; the bound only keeps a broken hub from filling memory.
const maxFrame = 1 << 20

// Events follows a run: it calls fn for each event, in order, and returns the run when the hub says its outcome is
// decided. It has no time limit of its own; ctx ends it. A stream that stops before the end frame (the hub died or
// restarted) is an error, and the caller may follow again: the log replays from the start.
func (c *Client) Events(ctx context.Context, id string, fn func(api.Event)) (api.Run, error) {
	req, err := request(ctx, "GET", "/v1/runs/"+url.PathEscape(id)+"/events", nil)
	if err != nil {
		return api.Run{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return api.Run{}, fmt.Errorf("hub events: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return api.Run{}, statusError(resp)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), maxFrame)
	name, data := "", ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if data == "" {
				continue
			}
			if run, done, err := handleFrame(name, data, fn); err != nil || done {
				return run, err
			}
			name, data = "", ""
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		}
	}
	if err := ctx.Err(); err != nil {
		return api.Run{}, err
	}
	if err := sc.Err(); err != nil {
		return api.Run{}, err
	}
	return api.Run{}, errors.New("the event stream ended before the run's outcome; the hub may have restarted")
}

// handleFrame passes an event to fn, or decodes the end frame. done is true for the end frame.
func handleFrame(name, data string, fn func(api.Event)) (run api.Run, done bool, err error) {
	if name == "end" {
		err = json.Unmarshal([]byte(data), &run)
		return run, true, err
	}
	var ev api.Event
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		return api.Run{}, false, fmt.Errorf("bad event from the hub: %w", err)
	}
	fn(ev)
	return api.Run{}, false, nil
}
