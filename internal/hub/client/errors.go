package client

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/koficodedat/idem/internal/hub/api"
)

// NoSocketError says there is no socket file: the hub never ran, or its state directory is somewhere else.
type NoSocketError struct{ Path string }

func (e *NoSocketError) Error() string { return "no hub socket at " + e.Path }

// StaleSocketError says the socket file exists and nobody listens on it: the hub died and left it.
type StaleSocketError struct{ Path string }

func (e *StaleSocketError) Error() string {
	return "the hub socket " + e.Path + " is stale: nothing listens on it"
}

// WedgedError says the hub took the connection and did not answer in time.
type WedgedError struct{ After string }

func (e *WedgedError) Error() string {
	return "the hub accepted the connection but did not answer within " + e.After
}

// ProtoError says the hub speaks another protocol major. The newer side wins: the client names the way forward.
type ProtoError struct{ Hub, Client int }

func (e *ProtoError) Error() string {
	if e.Hub > e.Client {
		return fmt.Sprintf("the hub speaks protocol %d and this idem speaks %d: upgrade this idem (`brew upgrade idem`)", e.Hub, e.Client)
	}
	return fmt.Sprintf("the hub speaks protocol %d and this idem speaks %d: restart the hub with the newer idem (`idem hub restart`)", e.Hub, e.Client)
}

// StatusError is a non-2xx answer from the hub. Msg is the hub's own words.
type StatusError struct {
	Code int
	Body api.ErrorBody
}

func (e *StatusError) Error() string {
	if e.Body.Error != "" {
		return e.Body.Error
	}
	return fmt.Sprintf("the hub answered %d %s", e.Code, http.StatusText(e.Code))
}

// Refused reports a submission the hub will not take because of what it names: the push should exit 2 with the
// reason on screen.
func (e *StatusError) Refused() bool { return e.Body.Code == api.CodeRefused }

// NotFound reports an unknown run.
func (e *StatusError) NotFound() bool {
	return e.Body.Code == api.CodeUnknownRun || e.Code == http.StatusNotFound
}

// Draining reports a hub that is restarting and takes no new runs.
func (e *StatusError) Draining() bool { return e.Body.Code == api.CodeDraining }

// IsDown reports an error that means there is no working hub to talk to: no socket, a stale one, or a wedged hub.
func IsDown(err error) bool {
	var a *NoSocketError
	var b *StaleSocketError
	var c *WedgedError
	var d *DownError
	return errors.As(err, &a) || errors.As(err, &b) || errors.As(err, &c) || errors.As(err, &d)
}

// DownError is what Ensure returns when the hub cannot be reached even after one try to start it. Its text is what
// the hook prints before it exits 2 (plan 3.4).
type DownError struct {
	Cause  error // why the last try failed
	Wedged bool  // the hub is alive but not answering; kicking it would do nothing
	Kick   error // the start command's own failure, when it failed
}

func (e *DownError) Unwrap() error { return e.Cause }

func (e *DownError) Error() string {
	text := "the hub is not running, so this push is not gated and is cancelled. Start it: `idem hub start` (or `idem hub install` once). " +
		"Or gate this push the old way: `IDEM_SYNC=1 git push`."
	if e.Wedged {
		text = "the hub is not answering (it is stuck), so this push is not gated and is cancelled. Restart it: `idem hub restart`. " +
			"Or gate this push the old way: `IDEM_SYNC=1 git push`."
	}
	if e.Kick != nil {
		text += " (starting it failed: " + e.Kick.Error() + ")"
	}
	return text
}
