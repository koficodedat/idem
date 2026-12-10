package daemon

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/koficodedat/idem/internal/hub/page"
)

// runPage is the hub's read-only run page (internal/hub/page) on its loopback port.
type runPage struct {
	ln   net.Listener
	port int
	srv  *http.Server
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
	return &runPage{ln: ln, port: ln.Addr().(*net.TCPAddr).Port}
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
	p.srv = page.NewServer(page.Options{Engine: h.eng, Port: p.port})
	go func() { _ = p.srv.Serve(p.ln) }()
	h.logf("run page on http://127.0.0.1:%d/ (this machine only)", p.port)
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
