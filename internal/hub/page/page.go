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
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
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
	// Token, when set, is what a browser must present once, as ?t=<token> on its first load. The page then makes a
	// session of its own, sets a cookie that holds the session's value (never the token) and moves the browser to the
	// same address without the token. Empty: the page needs no token, and anyone who can open a connection to 127.0.0.1
	// on this machine can read it.
	Token string
}

// SessionFor is how long a login lasts. maxSessions bounds how many a page keeps: the oldest goes first.
const (
	SessionFor  = 8 * time.Hour
	maxSessions = 64
)

// CookieName is the cookie of a page on this port. Nothing scopes a cookie by port over http: a browser sends the
// cookies of 127.0.0.1 to every port on this machine, so a server that another local user runs on any port can receive
// the cookie and replay it, and the port in the name is only a label. The value is a session value, not the token, so
// that a stolen cookie ends after SessionFor (and with the hub) and does not give the token away; but while it lasts it
// is a bearer credential. The token raises the bar for casual local access only. It does not stop a local user who can
// run a server and gets the owner's browser to visit it.
func CookieName(port int) string { return fmt.Sprintf("idem-hub-%d", port) }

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

	mu       sync.Mutex
	sessions []session // oldest first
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
//
// The cookie is SameSite=Strict, so a browser leaves it off a navigation that starts on another site (a click on the
// link in a GitHub status), and the first load of such a click has no cookie. A load without a session and without the
// marker parameter is therefore answered with a meta refresh to the same address plus the marker: the reload starts on
// this page, so it is same-site and carries the cookie (or, for a link with the token, is where the login happens: a
// Strict cookie set by a cross-site response is dropped). The marker is what keeps a load that still has no session
// from bouncing again.
func (p *page) authorize(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	target := cleanTarget(r.URL.Path)
	if c, err := r.Cookie(CookieName(p.o.Port)); err == nil && p.validSession(c.Value) {
		if q.Has("t") || q.Has(marker) { // the token never stays in the address; a redirect keeps only a route of this page
			http.Redirect(w, r, target, http.StatusSeeOther)
			return false
		}
		return true
	}
	t := q.Get("t")
	if t != "" && !same(t, p.o.Token) {
		return p.refuse(w)
	}
	if !q.Has(marker) {
		p.bounce(w, target, t != "")
		return false
	}
	if t == "" {
		return p.refuse(w)
	}
	v, err := p.newSession()
	if err != nil {
		http.Error(w, "the page could not make a session", http.StatusInternalServerError)
		return false
	}
	http.SetCookie(w, &http.Cookie{Name: CookieName(p.o.Port), Value: v, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: int(SessionFor / time.Second)})
	http.Redirect(w, r, target, http.StatusSeeOther)
	return false
}

// marker is the query parameter of the load a bounce sends the browser to.
const marker = "idem_r"

func (p *page) refuse(w http.ResponseWriter) bool {
	http.Error(w, "unauthorized: open the link that idem watch or idem queue --url prints", http.StatusUnauthorized)
	return false
}

// bounce answers a load that has no session with a one-time meta refresh to the same route plus the marker, and the
// token when the request had a right one. Only validated parts go into it: a route of this page and the token itself.
func (p *page) bounce(w http.ResponseWriter, target string, withToken bool) {
	v := url.Values{marker: {"1"}}
	if withToken {
		v.Set("t", p.o.Token)
	}
	next := html.EscapeString(target + "?" + v.Encode())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, "<!doctype html><meta charset=\"utf-8\"><meta http-equiv=\"refresh\" content=\"0;url=%s\"><title>idem</title>"+
		"<p>Opening the run page. <a href=\"%s\">Continue</a></p>\n", next, next)
}

// cleanTarget is where a redirect or a bounce may go: the queue or one run's page, whatever path the request had.
func cleanTarget(path string) string {
	if strings.HasPrefix(path, "/r/") && runID.MatchString(path[len("/r/"):]) {
		return path
	}
	return "/"
}

type session struct {
	value   string
	expires time.Time
}

// newSession makes a login: 32 random bytes, kept in memory only, so a restarted hub knows none.
func (p *page) newSession() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	s := session{value: hex.EncodeToString(raw), expires: p.o.Now().Add(SessionFor)}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune()
	p.sessions = append(p.sessions, s)
	if len(p.sessions) > maxSessions {
		p.sessions = p.sessions[len(p.sessions)-maxSessions:]
	}
	return s.value, nil
}

// validSession compares the value with every live session in constant time, so the answer does not say how much of a
// guess was right.
func (p *page) validSession(v string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune()
	ok := false
	for _, s := range p.sessions {
		if same(v, s.value) {
			ok = true
		}
	}
	return ok
}

// prune forgets the sessions that ended. The caller holds the lock.
func (p *page) prune() {
	now := p.o.Now()
	live := p.sessions[:0]
	for _, s := range p.sessions {
		if now.Before(s.expires) {
			live = append(live, s)
		}
	}
	p.sessions = live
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
