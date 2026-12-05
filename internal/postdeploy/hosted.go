package postdeploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	maxBody        = 4 << 20 // 4 MiB
	requestTimeout = 15 * time.Second
	maxRedirects   = 10
)

// Hosted fetches a page from the hosted site. The response is only compared, never run.
type Hosted interface {
	Get(ctx context.Context, rawURL string) (status int, body []byte, err error)
}

type hosted struct {
	client    *http.Client
	httpsOnly bool
}

// NewHosted returns a fetcher that allows https only. It sends no credentials or cookies, only Accept and
// Cache-Control: no-cache, and follows a redirect only if it stays on the host of the first request.
func NewHosted() Hosted { return newHosted(true, nil) }

// NewHostedInsecure is NewHosted that also allows http and a redirect to any host. It is used only under --url.
func NewHostedInsecure() Hosted { return newHosted(false, nil) }

// newHosted builds a fetcher; rt replaces the transport (tests trust a test certificate with it).
func newHosted(httpsOnly bool, rt http.RoundTripper) *hosted {
	h := &hosted{httpsOnly: httpsOnly}
	h.client = &http.Client{
		Transport: rt, // no Jar: cookies are never stored or sent
		Timeout:   requestTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("stopped after 10 redirects")
			}
			if !httpsOnly {
				return nil
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to %s refused: not https", req.URL.Redacted())
			}
			if req.URL.Host != via[0].URL.Host {
				return fmt.Errorf("redirect to another host (%s) refused", req.URL.Host)
			}
			return nil
		},
	}
	return h
}

// Get returns the status and body of rawURL. A body over 4 MiB is an error, never truncated.
func (h *hosted) Get(ctx context.Context, rawURL string) (int, []byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, nil, fmt.Errorf("bad URL: %w", err)
	}
	switch {
	case u.Host == "":
		return 0, nil, fmt.Errorf("%q has no host", rawURL)
	case u.User != nil:
		return 0, nil, fmt.Errorf("%q must not contain credentials", u.Redacted())
	case h.httpsOnly && u.Scheme != "https":
		return 0, nil, fmt.Errorf("%s must be https", u.Redacted())
	case u.Scheme != "https" && u.Scheme != "http":
		return 0, nil, fmt.Errorf("%s must be http or https", u.Redacted())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "text/html,application/json,*/*;q=0.8")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return 0, nil, err
	}
	if len(body) > maxBody {
		return 0, nil, fmt.Errorf("response from %s is over 4 MiB", u.Host)
	}
	return resp.StatusCode, body, nil
}
