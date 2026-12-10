package page

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const tok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func (w *world) tokenHandler() http.Handler {
	return New(Options{Engine: w.eng, Port: 7717, Zone: time.UTC, Token: tok})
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
		"no token":               {"/", ""},
		"run, no token":          {"/r/" + id1, ""},
		"wrong query":            {"/?t=nope", ""},
		"empty query":            {"/?t=", ""},
		"token as another key":   {"/?token=" + tok, ""},
		"wrong cookie":           {"/", "idem_page=nope"},
		"cookie of a prefix":     {"/", "idem_page=" + tok[:10]},
		"cookie of another name": {"/", "other=" + tok},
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

// The right token on the first load sets the cookie and moves to the same page without the token in the address.
func TestTheRightTokenSetsTheCookieAndTheCookieOpensThePage(t *testing.T) {
	w := newWorld(t)
	h := w.tokenHandler()
	rec := getWith(h, "/r/"+id1+"?t="+tok, "")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/r/"+id1 {
		t.Fatalf("first load: %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
	c := rec.Result().Cookies()
	if len(c) != 1 || c[0].Name != "idem_page" || c[0].Value != tok || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode || c[0].Path != "/" {
		t.Fatalf("cookies %+v", c)
	}
	if c[0].Secure {
		t.Error("the cookie is Secure on a page that is plain http: a browser would drop it")
	}
	if strings.Contains(rec.Header().Get("Location"), tok) || strings.Contains(rec.Body.String(), tok) {
		t.Error("the token is repeated in the address or body of the answer")
	}
	page := getWith(h, "/r/"+id1, "idem_page="+tok)
	if page.Code != 200 || !strings.Contains(page.Body.String(), id1) {
		t.Errorf("with the cookie: %d", page.Code)
	}
	if strings.Contains(page.Body.String(), tok) {
		t.Error("the page shows the token")
	}
	if page.Header().Get("Set-Cookie") != "" {
		t.Error("a request with the cookie got another")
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
