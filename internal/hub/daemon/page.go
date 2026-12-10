package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/koficodedat/idem/internal/hub/page"
	"github.com/koficodedat/idem/internal/hub/paths"
)

// runPage is the hub's read-only run page (internal/hub/page) on its loopback port.
type runPage struct {
	ln   net.Listener
	port int
	srv  *http.Server

	token string // what the page asks for; empty when hub.yml has no page-token. Never logged, never in a link.
}

// listenPage binds the run page's port before the engine starts, because the engine needs to know whether statuses may
// link to the page. A page that is off (hub.yml: page: false), or a port that is taken, is not an error for the hub: it
// runs without the page, says why once, and its statuses carry no link, so nothing points at a port another program
// holds.
func (h *proc) listenPage() *runPage {
	c := h.o.Config
	if !c.Page {
		return nil
	}
	ln, err := page.Listen(c.PagePort)
	if err != nil {
		h.logf("run page: not started, port %d is not available (%v). The hub runs without it and no status links to it. "+
			"Free the port, set page-port in hub.yml, or set page: false", c.PagePort, err)
		return nil
	}
	// The token is written only once the port is held: a hub that could not bind leaves no token behind, and does not
	// replace the one a running hub's owner still holds.
	token := ""
	if c.PageToken {
		var err error
		if token, err = writePageToken(h.o.StateDir); err != nil {
			// Never fall back to a page that asks for no token: the owner asked for one.
			_ = ln.Close()
			h.logf("run page: not started, its token could not be written (%v). The hub runs without it and no status links to it", err)
			return nil
		}
	}
	return &runPage{ln: ln, port: ln.Addr().(*net.TCPAddr).Port, token: token}
}

// origin is the page's address without a path, what hello says. A nil page has none.
func (p *runPage) origin() string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("http://127.0.0.1:%d", p.port)
}

// hasToken says whether the page asks for a token.
func (p *runPage) hasToken() bool { return p != nil && p.token != "" }

// writePageToken makes a new random token (32 bytes, hex) and writes it to <state>/page-token, readable by the owner
// only. It is written to a temporary file and renamed, so a reader sees the old token or the new one. A new hub makes a
// new token: the old one, and the cookies made from it, stop working.
func writePageToken(stateDir string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	path := paths.PageToken(stateDir)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(token), 0o600); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return token, nil
}

// url is the link a status of a run carries.
func (p *runPage) url(runID string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/r/%s", p.port, runID)
}

// pageURL is core.Options.PageURL: nil when there is no page.
func (p *runPage) pageURL() func(string) string {
	if p == nil {
		return nil
	}
	return p.url
}

// servePage starts answering. The engine exists by now.
func (h *proc) servePage(p *runPage) {
	if p == nil {
		return
	}
	p.srv = page.NewServer(page.Options{Engine: h.eng, Port: p.port, Token: p.token})
	go func() { _ = p.srv.Serve(p.ln) }()
	if p.token != "" {
		h.logf("run page on http://127.0.0.1:%d/ (this machine only; it asks for the token in %s)", p.port, paths.PageToken(h.o.StateDir))
		return
	}
	h.logf("run page on http://127.0.0.1:%d/ (this machine only, but anyone who can open a connection to 127.0.0.1 here can read it; "+
		"set page: false or page-token: true on a shared machine)", p.port)
}

// stop closes the page. A request in flight gets a moment.
func (p *runPage) stop() {
	if p == nil {
		return
	}
	if p.srv == nil { // never served: the listener is still ours
		_ = p.ln.Close()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = p.srv.Shutdown(ctx)
	_ = p.srv.Close()
}
