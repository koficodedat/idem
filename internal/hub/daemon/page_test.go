package daemon

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/paths"
)

// freePort is a port nothing listens on now.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func fetch(t *testing.T, port int, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// posts are the statuses GitHub took for the run of shaA.
func (h *hub) posts(runID string) []api.OutboxEntry {
	var out []api.OutboxEntry
	for _, e := range h.gh.Accepted(shaA) {
		if e.RunID == runID {
			out = append(out, e)
		}
	}
	return out
}

// With the page on, the hub serves it on its port and every status of a run links to the run's page there.
func TestThePageIsServedAndStatusesLinkToIt(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = true, port
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	if code, body := fetch(t, port, "/"); code != 200 || !strings.Contains(body, "Recently finished") {
		t.Errorf("queue page: %d %s", code, body)
	}
	if code, body := fetch(t, port, "/r/"+run.ID); code != 200 || !strings.Contains(body, run.ID) {
		t.Errorf("run page: %d %s", code, body)
	}
	want := fmt.Sprintf("http://127.0.0.1:%d/r/%s", port, run.ID)
	posts := h.posts(run.ID)
	if len(posts) == 0 {
		t.Fatal("nothing was posted")
	}
	for _, p := range posts {
		if p.TargetURL != want {
			t.Errorf("%s post links to %q, want %q", p.Kind, p.TargetURL, want)
		}
	}
}

func TestThePageIsOffWhenTheConfigSaysSo(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = false, port
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	if c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
		c.Close()
		t.Error("something listens on the page port with the page off")
	}
	for _, p := range h.posts(run.ID) {
		if p.TargetURL != "" {
			t.Errorf("%s post links to %q with the page off", p.Kind, p.TargetURL)
		}
	}
}

func (h *hub) hello() api.Hello {
	h.t.Helper()
	_, res, err := client.Connect(context.Background(), h.opts())
	if err != nil {
		h.t.Fatal(err)
	}
	return res.Hello
}

// Hello is how a command learns where the page is: from the hub that runs, which knows if it bound.
func TestHelloSaysWhereThePageIsAndOnlyWhenItIsBound(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = true, port
	h.start()
	if got := h.hello(); got.PageURL != fmt.Sprintf("http://127.0.0.1:%d", port) || got.PageToken {
		t.Errorf("a page without a token: %+v", got)
	}

	tok := newHub(t)
	tok.o.Config.Page, tok.o.Config.PagePort, tok.o.Config.PageToken = true, freePort(t), true
	tok.start()
	if got := tok.hello(); got.PageURL == "" || !got.PageToken {
		t.Errorf("a page with a token: %+v", got)
	}

	off := newHub(t)
	off.o.Config.Page, off.o.Config.PagePort, off.o.Config.PageToken = false, freePort(t), true
	off.start()
	if got := off.hello(); got.PageURL != "" || got.PageToken {
		t.Errorf("a page that is off: %+v", got)
	}

	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	taken := newHub(t)
	taken.o.Config.Page, taken.o.Config.PagePort = true, other.Addr().(*net.TCPAddr).Port
	taken.start()
	if got := taken.hello(); got.PageURL != "" {
		t.Errorf("a page whose port is taken: %+v", got)
	}
}

// A page that did not bind has no use for a token: the file is written only after the port is held, so a hub that
// could not bind leaves no token on disk (and does not replace one that a running hub's owner still uses).
func TestNoTokenIsWrittenWhenThePortIsTaken(t *testing.T) {
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort, h.o.Config.PageToken = true, other.Addr().(*net.TCPAddr).Port, true
	h.start()
	if _, err := os.Stat(paths.PageToken(h.dir)); !os.IsNotExist(err) {
		t.Errorf("a token file exists although the page did not start: %v", err)
	}
}

// A port that is taken must not stop the hub: it runs, warns once, and posts no link to a page it does not have.
func TestAPortInUseLeavesTheHubRunningWithoutALink(t *testing.T) {
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	port := other.Addr().(*net.TCPAddr).Port
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = true, port
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	if got := h.runState(run.ID); got.Outcome != api.OutcomePass {
		t.Errorf("outcome %q", got.Outcome)
	}
	log := h.log.String()
	if !strings.Contains(log, "run page") || !strings.Contains(log, fmt.Sprint(port)) || strings.Count(log, "run page") != 1 {
		t.Errorf("want one warning that names the run page and the port, log:\n%s", log)
	}
	for _, p := range h.posts(run.ID) {
		if p.TargetURL != "" {
			t.Errorf("%s post links to %q although the page did not start", p.Kind, p.TargetURL)
		}
	}
}

// With page-token the hub writes a token file only the owner can read, the page asks for it, and the links on the
// statuses carry none.
func TestAPageTokenIsWrittenAndRequired(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort, h.o.Config.PageToken = true, port, true
	h.start()
	b, err := os.ReadFile(paths.PageToken(h.dir))
	if err != nil {
		t.Fatal(err)
	}
	token := string(b)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(token) {
		t.Fatalf("token file holds %q, want 64 hex characters (32 random bytes)", token)
	}
	if fi, _ := os.Stat(paths.PageToken(h.dir)); fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v, want 0600", fi.Mode().Perm())
	}
	if code, body := fetch(t, port, "/"); code != 200 || !strings.Contains(body, `http-equiv="refresh"`) || strings.Contains(body, "Recently finished") {
		t.Errorf("a load without the token: %d, want the bounce and no page:\n%s", code, body)
	}
	if code, _ := fetch(t, port, "/?idem_r=1"); code != http.StatusUnauthorized {
		t.Errorf("the reload without the token: %d, want 401", code)
	}
	// What a browser does with the link that has the token: the bounce, then the reload that logs in and the redirect.
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	resp, err := hc.Get(fmt.Sprintf("http://127.0.0.1:%d/?t=%s", port, token))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = hc.Get(fmt.Sprintf("http://127.0.0.1:%d/?idem_r=1&t=%s", port, token))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "<h1>Queue</h1>") {
		t.Errorf("with the token: %d (the cookie and the redirect should lead to the page)\n%s", resp.StatusCode, body)
	}
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	want := fmt.Sprintf("http://127.0.0.1:%d/r/%s", port, run.ID)
	for _, p := range h.posts(run.ID) {
		if p.TargetURL != want {
			t.Errorf("%s post links to %q, want %q with no token", p.Kind, p.TargetURL, want)
		}
	}
	if strings.Contains(h.log.String(), token) {
		t.Error("the token is in the hub's log")
	}
}

// A token that cannot be written leaves the hub running without the page: never a page that asked for no token.
func TestATokenThatCannotBeWrittenTurnsThePageOff(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	if err := os.Mkdir(paths.PageToken(h.dir), 0o700); err != nil { // a directory where the file goes
		t.Fatal(err)
	}
	h.o.Config.Page, h.o.Config.PagePort, h.o.Config.PageToken = true, port, true
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	if c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
		c.Close()
		t.Error("the page is up without its token")
	}
	if !strings.Contains(h.log.String(), "run page") {
		t.Errorf("no line about the page in the log:\n%s", h.log)
	}
	for _, p := range h.posts(run.ID) {
		if p.TargetURL != "" {
			t.Errorf("%s post links to %q", p.Kind, p.TargetURL)
		}
	}
}

func TestStartingTheHubNamesThePageAddressInTheLog(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = true, port
	h.start()
	want := fmt.Sprintf("run page on http://127.0.0.1:%d/", port)
	if !strings.Contains(h.log.String(), want) {
		t.Errorf("the log lacks %q:\n%s", want, h.log)
	}
}

func TestThePageStopsWithTheHub(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = true, port
	h.start()
	if code, _ := fetch(t, port, "/"); code != 200 {
		t.Fatalf("the page is not up: %d", code)
	}
	h.cancel()
	h.wait(5 * time.Second)
	if c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
		c.Close()
		t.Error("the page port is still open after the hub stopped")
	}
}
