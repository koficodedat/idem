// Package client talks to the hub over its unix socket (plan 2.3 and 3.4). Dial and Hello have a 2 second limit and
// tell a missing socket, a stale one and a wedged hub apart, so the hook can fail closed with the right message.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/version"
)

const defaultTimeout = 2 * time.Second

// Options say where the hub is and how patient to be.
type Options struct {
	Socket       string
	DialTimeout  time.Duration // default 2 s
	HelloTimeout time.Duration // default 2 s
	CallTimeout  time.Duration // for calls other than hello and streams; default 30 s
	Version      string        // this idem's version, for the skew notice; default the build's
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func (o Options) dialTimeout() time.Duration  { return orDefault(o.DialTimeout, defaultTimeout) }
func (o Options) helloTimeout() time.Duration { return orDefault(o.HelloTimeout, defaultTimeout) }
func (o Options) callTimeout() time.Duration  { return orDefault(o.CallTimeout, 30*time.Second) }

func (o Options) version() string {
	if o.Version != "" {
		return o.Version
	}
	return version.Version
}

// Client is a connection factory for one hub. It is safe for concurrent use.
type Client struct {
	o    Options
	http *http.Client
}

// HelloResult is the hub's hello and a notice for the person, empty when there is nothing to say.
type HelloResult struct {
	Hello  api.Hello
	Notice string
}

// classify turns a dial error into the typed error for it.
func classify(path string, err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return &NoSocketError{Path: path}
	case errors.Is(err, syscall.ECONNREFUSED):
		return &StaleSocketError{Path: path}
	case errors.Is(err, os.ErrDeadlineExceeded):
		return &WedgedError{After: defaultTimeout.String()}
	}
	return err
}

// Dial checks that something accepts connections on the socket and returns a client for it. It does not speak to
// the hub: call Hello (or use Connect) for that. The errors are *NoSocketError, *StaleSocketError, or a plain error
// for anything else.
func Dial(ctx context.Context, o Options) (*Client, error) {
	d := net.Dialer{Timeout: o.dialTimeout()}
	probe, err := d.DialContext(ctx, "unix", o.Socket)
	if err != nil {
		return nil, classify(o.Socket, err)
	}
	_ = probe.Close()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "unix", o.Socket)
		},
		DisableCompression: true,
	}
	return &Client{o: o, http: &http.Client{Transport: tr}}, nil
}

// Hello asks the hub who it is, within the hello timeout. A hub that does not answer in time is *WedgedError. A hub
// of another protocol major is *ProtoError.
func (c *Client) Hello(ctx context.Context) (HelloResult, error) {
	ctx, cancel := context.WithTimeout(ctx, c.o.helloTimeout())
	defer cancel()
	var h api.Hello
	if err := c.do(ctx, "GET", "/v1/hello", nil, &h); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return HelloResult{}, &WedgedError{After: c.o.helloTimeout().String()}
		}
		return HelloResult{}, err
	}
	if h.Proto != api.Proto {
		return HelloResult{}, &ProtoError{Hub: h.Proto, Client: api.Proto}
	}
	return HelloResult{Hello: h, Notice: Skew(h.Version, c.o.version())}, nil
}

// Connect is Dial and Hello.
func Connect(ctx context.Context, o Options) (*Client, HelloResult, error) {
	c, err := Dial(ctx, o)
	if err != nil {
		return nil, HelloResult{}, err
	}
	res, err := c.Hello(ctx)
	if err != nil {
		return nil, HelloResult{}, err
	}
	return c, res, nil
}

// request builds a request for a path on the hub. The host is a placeholder: the transport always dials the socket.
func request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://idem-hub"+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// statusError reads the hub's error body from a non-2xx answer.
func statusError(resp *http.Response) error {
	var body api.ErrorBody
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
	return &StatusError{Code: resp.StatusCode, Body: body}
}

// do makes one call and decodes the JSON answer into out (when not nil).
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	req, err := request(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("hub %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return statusError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("hub %s %s: bad answer: %w", method, path, err)
	}
	return nil
}

// call is do with the call timeout.
func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, c.o.callTimeout())
	defer cancel()
	return c.do(ctx, method, path, body, out)
}
