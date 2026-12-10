package page

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const tok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

const cookie = "idem-hub-7717" // the cookie's name carries the port

func (w *world) tokenHandler() http.Handler {
	return New(Options{Engine: w.eng, Port: 7717, Zone: time.UTC, Token: tok})
}

// tokenHandlerAt is a page with a token whose clock the test moves.
func (w *world) tokenHandlerAt(now *time.Time) http.Handler {
	return New(Options{Engine: w.eng, Port: 7717, Zone: time.UTC, Token: tok, Now: func() time.Time { return *now }})
}

// login does the first load with the token and returns the session value the page put in the cookie.
func login(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := getWith(h, "/?t="+tok, "")
	c := rec.Result().Cookies()
	if rec.Code != http.StatusSeeOther || len(c) != 1 {
		t.Fatalf("login: %d, cookies %+v", rec.Code, c)
	}
	return c[0].Value
}

func getWith(h http.Handler, path, cookie string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	req.Host = host
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// With a token, a request that has neither the token nor the cookie gets nothing from the page.
func TestWithATokenNothingIsServedWithoutIt(t *testing.T) {
	w := newWorld(t)
	for name, c := range map[string]struct{ path, cookie string }{
		"no token":                       {"/", ""},
		"run, no token":                  {"/r/" + id1, ""},
		"wrong query":                    {"/?t=nope", ""},
		"empty query":                    {"/?t=", ""},
		"token as another key":           {"/?token=" + tok, ""},
		"wrong cookie":                   {"/", cookie + "=nope"},
		"cookie of a prefix":             {"/", cookie + "=" + tok[:10]},
		"cookie of another name":         {"/", "other=" + tok},
		"the master token as the cookie": {"/", cookie + "=" + tok},
		"a session that was never made":  {"/", cookie + "=" + strings.Repeat("ab", 32)},
	} {
		rec := getWith(w.tokenHandler(), c.path, c.cookie)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "alpha") || strings.Contains(rec.Body.String(), tok) {
			t.Errorf("%s: the answer has page content or the token:\n%s", name, rec.Body)
		}
		if rec.Header().Get("Set-Cookie") != "" {
			t.Errorf("%s: a cookie was set for a request without the token", name)
		}
		if rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s: the refusal lacks the security headers: %v", name, rec.Header())
		}
	}
}

// The right token on the first load makes a session: the cookie holds a value the hub made for this login, never the
// token. Browsers send a cookie for 127.0.0.1 to every local port, so the cookie must be worth nothing elsewhere.
func TestTheRightTokenMakesASessionCookieThatIsNotTheToken(t *testing.T) {
	w := newWorld(t)
	h := w.tokenHandler()
	rec := getWith(h, "/r/"+id1+"?t="+tok, "")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/r/"+id1 {
		t.Fatalf("first load: %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
	c := rec.Result().Cookies()
	if len(c) != 1 || c[0].Name != cookie || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode || c[0].Path != "/" || c[0].MaxAge != 8*60*60 {
		t.Fatalf("cookies %+v", c)
	}
	if c[0].Secure {
		t.Error("the cookie is Secure on a page that is plain http: a browser would drop it")
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(c[0].Value) || c[0].Value == tok {
		t.Errorf("session value %q: want 32 random bytes in hex, not the token", c[0].Value)
	}
	if strings.Contains(strings.Join(rec.Header().Values("Set-Cookie"), "\n"), tok) {
		t.Error("the master token is in Set-Cookie")
	}
	// The token does not stay in the address bar or in a Referer.
	if loc := rec.Header().Get("Location"); strings.Contains(loc, tok) || strings.Contains(loc, "t=") || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("Location %q, Referrer-Policy %q", loc, rec.Header().Get("Referrer-Policy"))
	}
	if strings.Contains(rec.Body.String(), tok) {
		t.Error("the token is in the body of the redirect")
	}
	page := getWith(h, "/r/"+id1, cookie+"="+c[0].Value)
	if page.Code != 200 || !strings.Contains(page.Body.String(), id1) {
		t.Errorf("with the session cookie: %d", page.Code)
	}
	if strings.Contains(page.Body.String(), tok) || strings.Contains(page.Body.String(), c[0].Value) {
		t.Error("the page shows the token or the session value")
	}
	if page.Header().Get("Set-Cookie") != "" {
		t.Error("a request with the cookie got another")
	}
}

// Every login is its own session, and ending one leaves the others.
func TestEachLoginMakesAnotherSession(t *testing.T) {
	w := newWorld(t)
	h := w.tokenHandler()
	a, b := login(t, h), login(t, h)
	if a == b {
		t.Fatal("two logins got the same session value")
	}
	for _, v := range []string{a, b} {
		if rec := getWith(h, "/", cookie+"="+v); rec.Code != 200 {
			t.Errorf("session %s…: %d", v[:8], rec.Code)
		}
	}
}

func TestASessionEndsAfterEightHours(t *testing.T) {
	w := newWorld(t)
	now := t0
	h := w.tokenHandlerAt(&now)
	v := login(t, h)
	now = t0.Add(8*time.Hour - time.Second)
	if rec := getWith(h, "/", cookie+"="+v); rec.Code != 200 {
		t.Errorf("just before the end: %d", rec.Code)
	}
	now = t0.Add(8*time.Hour + time.Second)
	if rec := getWith(h, "/", cookie+"="+v); rec.Code != http.StatusUnauthorized {
		t.Errorf("after the end: %d, want 401", rec.Code)
	}
}

// A hub that restarted has no sessions: a cookie from before is unknown to it.
func TestASessionOfAnotherHubIsRefused(t *testing.T) {
	w := newWorld(t)
	v := login(t, w.tokenHandler())
	if rec := getWith(w.tokenHandler(), "/", cookie+"="+v); rec.Code != http.StatusUnauthorized {
		t.Errorf("a session the page did not make: %d, want 401", rec.Code)
	}
}

func TestThePortIsInTheCookieName(t *testing.T) {
	w := newWorld(t)
	h := New(Options{Engine: w.eng, Port: 7800, Zone: time.UTC, Token: tok})
	req := httptest.NewRequest("GET", "/?t="+tok, nil)
	req.Host = "127.0.0.1:7800"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if c := rec.Result().Cookies(); len(c) != 1 || c[0].Name != "idem-hub-7800" {
		t.Errorf("cookies %+v", c)
	}
}

// Sessions that nobody uses again do not pile up.
func TestSessionsAreBounded(t *testing.T) {
	w := newWorld(t)
	h := w.tokenHandler()
	first := login(t, h)
	for i := 0; i < maxSessions+10; i++ {
		login(t, h)
	}
	if rec := getWith(h, "/", cookie+"="+first); rec.Code != http.StatusUnauthorized {
		t.Errorf("the oldest session outlived %d newer ones: %d", maxSessions, rec.Code)
	}
}

// The token is checked after the host: a rebinding page that somehow had the token still gets 403.
func TestTheHostIsStillCheckedFirstWithAToken(t *testing.T) {
	w := newWorld(t)
	req := httptest.NewRequest("GET", "/?t="+tok, nil)
	req.Host = "evil.example:7717"
	rec := httptest.NewRecorder()
	w.tokenHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Header().Get("Set-Cookie") != "" {
		t.Errorf("status %d, cookie %q", rec.Code, rec.Header().Get("Set-Cookie"))
	}
}

func TestWithoutATokenNoCookieIsNeeded(t *testing.T) {
	w := newWorld(t)
	if rec := get(w.handler(), "GET", "/?t=anything", host); rec.Code != 200 || rec.Header().Get("Set-Cookie") != "" {
		t.Errorf("status %d, cookie %q", rec.Code, rec.Header().Get("Set-Cookie"))
	}
}

// A log directory holds job logs and artifacts. Only <job>.log is ever read: nothing else in the directory, and nothing
// under a secrets directory, reaches the page.
func TestOnlyJobLogsAreReadFromTheLogDir(t *testing.T) {
	w := newWorld(t)
	for _, d := range []string{"secrets", "artifacts/test", "idem/secrets"} {
		if err := os.MkdirAll(filepath.Join(w.logs, d), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.logs, d, "test.log"), []byte("SECRET VALUE\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.logs, d, "token"), []byte("SECRET VALUE\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w.write(t, "test", "ordinary output\n")
	for _, path := range []string{"/", "/r/" + id1} {
		body := get(w.handler(), "GET", path, host).Body.String()
		if strings.Contains(body, "SECRET VALUE") {
			t.Errorf("%s: a file that is not a job log was shown", path)
		}
	}
	if body := get(w.handler(), "GET", "/r/"+id1, host).Body.String(); !strings.Contains(body, "ordinary output") {
		t.Error("the job log itself is gone")
	}
}
