// Package page is the hub's run page: a read-only view of the queue and of each run, on 127.0.0.1 only (plan 7.3).
//
// What it is: plain HTML made on the server, no script, no style sheet or picture from anywhere else, no form. It
// answers GET and nothing else, and no request changes anything: cancel stays on the unix socket. It is for a browser on
// this machine. It is not reachable from another device, and it must not become so by accident, so:
//
//   - the listener is bound to 127.0.0.1, never to all interfaces;
//   - a request is answered only when its Host header is exactly 127.0.0.1:<port> or localhost:<port>, so a web page
//     that rebinds its own name to 127.0.0.1 gets a 403 and nothing else;
//   - no CORS header is ever sent, so no other page can read an answer;
//   - a strict Content-Security-Policy and Cache-Control: no-store go on every answer;
//   - a run is found by its id, which must have the form the hub makes, and its logs are read only through
//     internal/hub/runlog, which keeps to the run's own log directory.
package page

import (
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// Engine is what the page reads from the hub's engine. *core.Engine has all of it.
type Engine interface {
	Runs() []api.Run
	Get(id string) (api.Run, bool)
	Events(id string) ([]api.Event, error)
	Queue() (queued []api.Run, place map[string]int, wait map[string]time.Duration)
	Health() api.Health
}

// Options set up the page.
type Options struct {
	Engine Engine
	// Port is the port the listener has: the Host header must carry it.
	Port int
	// Now is the clock for ages; default time.Now. Zone shows times; default the machine's own.
	Now  func() time.Time
	Zone *time.Location
	// Token, when set, is what a browser must present: as ?t=<token> on its first load (the page then sets a cookie and
	// moves to the same address without it) or as that cookie. Empty: the page needs no token, and anyone who can open
	// a connection to 127.0.0.1 on this machine can read it.
	Token string
}

// CookieName is the cookie that carries the token after the first load.
const CookieName = "idem_page"

// Policy is the Content-Security-Policy of every answer. The page has inline style and nothing else: no script, no
// font, no picture, no frame, no form, no connection to anywhere.
const Policy = "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// runID is the form of an id the hub makes (internal/hub/store.NewRunID).
var runID = regexp.MustCompile(`^r-[0-9]{8}-[0-9]{6}-[0-9a-f]{7}$`)

// Listen opens the page's port on 127.0.0.1. A port that is taken is an error the caller reports.
func Listen(port int) (net.Listener, error) {
	return net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
}

// NewServer is an HTTP server for the page, with timeouts that keep a slow client from holding it.
func NewServer(o Options) *http.Server {
	return &http.Server{
		Handler: New(o), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10,
	}
}

type page struct {
	o     Options
	hosts map[string]bool
}

// New is the page's handler.
func New(o Options) http.Handler {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Zone == nil {
		o.Zone = time.Local
	}
	p := &page{o: o, hosts: map[string]bool{
		fmt.Sprintf("127.0.0.1:%d", o.Port): true,
		fmt.Sprintf("localhost:%d", o.Port): true,
	}}
	return http.HandlerFunc(p.serve)
}

// authorize checks the token. It returns true when the request may go on. The token in the address is exchanged for a
// cookie and the browser is sent to the same path without it, so it does not stay in the history or in a referrer.
func (p *page) authorize(w http.ResponseWriter, r *http.Request) bool {
	if c, err := r.Cookie(CookieName); err == nil && same(c.Value, p.o.Token) {
		return true
	}
	if same(r.URL.Query().Get("t"), p.o.Token) {
		http.SetCookie(w, &http.Cookie{Name: CookieName, Value: p.o.Token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
		return false
	}
	http.Error(w, "unauthorized: open the link that idem watch or idem queue --url prints", http.StatusUnauthorized)
	return false
}

// same compares two tokens in constant time.
func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// serve puts the security headers on, refuses a host that is not ours and a method that is not a read, and routes.
func (p *page) serve(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", Policy)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	if !p.hosts[r.Host] {
		http.Error(w, "forbidden: this page answers only on 127.0.0.1 and localhost", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		http.Error(w, "this page is read-only", http.StatusMethodNotAllowed)
		return
	}
	if p.o.Token != "" && !p.authorize(w, r) {
		return
	}
	switch path := r.URL.Path; {
	case path == "/":
		p.index(w)
	case strings.HasPrefix(path, "/r/") && runID.MatchString(path[len("/r/"):]):
		p.run(w, path[len("/r/"):])
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}
