package page

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

const (
	sha  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sha2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	id1  = "r-20261208-140000-aaaaaaa"
	id2  = "r-20261208-140100-bbbbbbb"
	id3  = "r-20261208-140200-ccccccc"
)

var t0 = time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

// fakeEngine answers from fixed data.
type fakeEngine struct {
	runs   []api.Run
	events map[string][]api.Event
	place  map[string]int
	wait   map[string]time.Duration
	outbox int
	pause  *api.Pause
}

func (f *fakeEngine) Runs() []api.Run { return f.runs }
func (f *fakeEngine) Get(id string) (api.Run, bool) {
	for _, r := range f.runs {
		if r.ID == id {
			return r, true
		}
	}
	return api.Run{}, false
}
func (f *fakeEngine) Events(id string) ([]api.Event, error) { return f.events[id], nil }
func (f *fakeEngine) Queue() ([]api.Run, map[string]int, map[string]time.Duration) {
	var q []api.Run
	for _, r := range f.runs {
		if r.State == api.StateQueued {
			q = append(q, r)
		}
	}
	return q, f.place, f.wait
}
func (f *fakeEngine) Health() api.Health {
	return api.Health{Proto: api.Proto, Outbox: f.outbox, Pause: f.pause}
}

func jobEv(id string, sec int, text string) api.Event {
	return api.Event{Time: t0.Add(time.Duration(sec) * time.Second), RunID: id, Kind: api.EventJob, Text: text}
}

// world is a repository with a log directory, a running run with two jobs, a queued run and a failed run.
type world struct {
	eng    *fakeEngine
	common string
	logs   string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	common := filepath.Join(t.TempDir(), "alpha", ".git")
	logs := filepath.Join(common, "idem", "logs", sha, "20261208-140000-ab12")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := api.RepoRef{CommonDir: common, Name: "alpha"}
	running := api.Run{ID: id1, Repo: repo, Sha: sha, Ref: "refs/heads/feature-x", Class: api.ClassNormal, State: api.StateRunning,
		Submitted: t0, Started: t0.Add(5 * time.Second), LogDir: logs}
	queued := api.Run{ID: id2, Repo: repo, Sha: sha2, Ref: "refs/heads/other", Class: api.ClassHeld, State: api.StateQueued, Submitted: t0.Add(time.Minute)}
	failed := api.Run{ID: id3, Repo: repo, Sha: strings.Repeat("c", 40), Ref: "refs/heads/old", Class: api.ClassNormal, State: api.StateDone,
		Outcome: api.OutcomeFailure, Detail: "failed: test", Submitted: t0.Add(-time.Hour), Ended: t0.Add(-50 * time.Minute)}
	return &world{common: common, logs: logs, eng: &fakeEngine{
		runs: []api.Run{failed, running, queued},
		events: map[string][]api.Event{id1: {
			{Time: t0, RunID: id1, Kind: api.EventState, State: api.StateQueued, Text: "queued"},
			jobEv(id1, 6, "running 0/2 · lint started · 1s in"),
			jobEv(id1, 7, "running 0/2 · test started · 2s in"),
			jobEv(id1, 20, "running 1/2 · lint passed in 14s · 15s in"),
		}},
		place:  map[string]int{id2: 1},
		wait:   map[string]time.Duration{id2: 13 * time.Minute},
		outbox: 3,
	}}
}

func (w *world) write(t *testing.T, job, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(w.logs, job+".log"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (w *world) handler() http.Handler {
	return New(Options{Engine: w.eng, Port: 7717, Zone: time.UTC, Now: func() time.Time { return t0.Add(2 * time.Minute) }})
}

// get sends a request with the given method, path and Host, straight to the handler.
func get(h http.Handler, method, path, host string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const host = "127.0.0.1:7717"

func TestTheQueuePageShowsRunningQueuedAndTheOutbox(t *testing.T) {
	w := newWorld(t)
	rec := get(w.handler(), "GET", "/", host)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"alpha", "feature-x", "aaaaaaa", "/r/" + id1, // the running run
		"other", "bbbbbbb", "/r/" + id2, "held", "#1", "~13m", // the queued run: its place, class and wait
		"3 status post(s) waiting to reach GitHub", // the outbox backlog
		"/r/" + id3, "failure", // a recent run, linked
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the queue page lacks %q:\n%s", want, body)
		}
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content type %q", ct)
	}
}

// While the hub starts no runs, the queue page and the page of a waiting run say why, in the words of the status, and do
// not show a wait the hub knew before the pause.
func TestAPausedHubSaysWhyOnTheQueueAndTheRunPage(t *testing.T) {
	w := newWorld(t)
	w.eng.pause = &api.Pause{Cause: api.PauseDocker, Text: "Docker is not answering", Since: t0}
	const line = "queued · Docker is not answering"
	body := get(w.handler(), "GET", "/", host).Body.String()
	for _, want := range []string{line, "dispatch is paused", "start by themselves"} {
		if !strings.Contains(body, want) {
			t.Errorf("the queue page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "~13m") {
		t.Errorf("the queue page shows a wait while paused:\n%s", body)
	}
	run := get(w.handler(), "GET", "/r/"+id2, host).Body.String()
	if !strings.Contains(run, line) {
		t.Errorf("the page of the waiting run lacks %q:\n%s", line, run)
	}
	// A run that is not waiting does not get the line.
	if running := get(w.handler(), "GET", "/r/"+id1, host).Body.String(); strings.Contains(running, line) {
		t.Errorf("the page of a running run says it is queued:\n%s", running)
	}
	// Not paused: none of it.
	w.eng.pause = nil
	if body := get(w.handler(), "GET", "/", host).Body.String(); strings.Contains(body, "paused") || strings.Contains(body, "Docker") {
		t.Errorf("the queue page of a hub that dispatches mentions a pause:\n%s", body)
	}
}

func TestAnEmptyQueueSaysSo(t *testing.T) {
	rec := get(New(Options{Engine: &fakeEngine{}, Port: 7717}), "GET", "/", host)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "nothing is running or waiting") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestTheRunPageShowsJobsTimingsAndTheLogTailOfARunningJob(t *testing.T) {
	w := newWorld(t)
	w.write(t, "test", "\x1b[32mcompiling\x1b[0m\nrunning the tests\n")
	w.write(t, "lint", "lint is done and its log is not shown\n")
	rec := get(w.handler(), "GET", "/r/"+id1, host)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"alpha", "feature-x", "aaaaaaa", id1, "running", "normal",
		"lint", "passed", "14s", "test", // jobs and how long they took
		"compiling\nrunning the tests", // the running job's log, cleaned
		"14:00:05",                     // when it started
		`http-equiv="refresh"`,         // a running run reloads itself
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the run page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "lint is done") {
		t.Error("the log of a job that passed is shown")
	}
	if strings.Contains(body, "\x1b") {
		t.Error("terminal codes reached the page")
	}
}

func TestAFinishedRunShowsItsOutcomeAndTheLogOfAFailedJob(t *testing.T) {
	w := newWorld(t)
	w.eng.runs[1].State, w.eng.runs[1].Outcome, w.eng.runs[1].Detail = api.StateDone, api.OutcomeFailure, "failed: test"
	w.eng.runs[1].Ended = t0.Add(30 * time.Second)
	w.eng.events[id1] = append(w.eng.events[id1], jobEv(id1, 30, "running 2/2 · test failed in 24s · 30s in"))
	w.write(t, "test", "FAIL: TestSomething\n")
	body := get(w.handler(), "GET", "/r/"+id1, host).Body.String()
	for _, want := range []string{"failure", "failed: test", "FAIL: TestSomething"} {
		if !strings.Contains(body, want) {
			t.Errorf("lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `http-equiv="refresh"`) {
		t.Error("a finished run keeps reloading")
	}
}

func TestTheLogTailIsLimitedToTheLast64KiB(t *testing.T) {
	w := newWorld(t)
	w.write(t, "test", "FIRST LINE\n"+strings.Repeat("filler line of the test log\n", 5000)+"LAST LINE\n")
	body := get(w.handler(), "GET", "/r/"+id1, host).Body.String()
	if strings.Contains(body, "FIRST LINE") || !strings.Contains(body, "LAST LINE") {
		t.Error("the tail is not the end of the log")
	}
	if len(body) > 64<<10+16<<10 {
		t.Errorf("the page is %d bytes for a 64 KiB tail", len(body))
	}
}

func TestEveryValueIsEscaped(t *testing.T) {
	w := newWorld(t)
	const evil = `<script>alert(1)</script>`
	w.eng.runs[1].Ref = "refs/heads/" + evil + `"onmouseover="x`
	w.eng.runs[1].Repo.Name = evil
	w.eng.runs[1].Detail = "failed: " + evil
	w.eng.runs[2].Ref = "refs/heads/" + evil
	w.eng.runs[0].Ref = "refs/heads/" + evil
	w.eng.events[id1] = append(w.eng.events[id1],
		jobEv(id1, 21, "waiting · "+evil+": "+evil),      // not a job name: it is only a line of progress
		jobEv(id1, 22, "running 1/2 · "+evil+" started"), // likewise
		jobEv(id1, 23, "waiting · e2e: "+evil))           // a real job whose reason is hostile
	w.write(t, "test", evil+"\n")
	for _, path := range []string{"/", "/r/" + id1, "/r/" + id2, "/r/" + id3} {
		body := get(w.handler(), "GET", path, host).Body.String()
		if strings.Contains(body, "<script>") || strings.Contains(body, `"onmouseover=`) {
			t.Errorf("%s: unescaped text reached the page:\n%s", path, body)
		}
		if path == "/r/"+id1 && !strings.Contains(body, "&lt;script&gt;") {
			t.Errorf("%s: the hostile text is gone instead of shown escaped", path)
		}
	}
}

func TestThePageHasNoScriptNoCrossOriginAssetAndNoForm(t *testing.T) {
	w := newWorld(t)
	for _, path := range []string{"/", "/r/" + id1} {
		body := get(w.handler(), "GET", path, host).Body.String()
		for _, bad := range []string{"<script", "<form", "<link", "<img", "<iframe", "<object", "src=", "http://", "https://", "@import", "url("} {
			if strings.Contains(strings.ToLower(body), bad) {
				t.Errorf("%s: the page has %q", path, bad)
			}
		}
	}
}

func TestOnlyTheLoopbackHostAtTheRightPortIsAnswered(t *testing.T) {
	w := newWorld(t)
	for _, h := range []string{"127.0.0.1:7717", "localhost:7717"} {
		if rec := get(w.handler(), "GET", "/", h); rec.Code != 200 {
			t.Errorf("Host %q: status %d", h, rec.Code)
		}
	}
	for _, h := range []string{
		"", "127.0.0.1", "localhost", "127.0.0.1:7718", "localhost:80", "[::1]:7717", "0.0.0.0:7717", "evil.example:7717",
		"evil.example", "127.0.0.1:7717.evil.example", "localhost:7717.evil.example", "127.0.0.1.evil.example:7717", "LOCALHOST:7717",
		"127.0.0.1:7717 ", " 127.0.0.1:7717", "127.0.0.1:7717,evil.example", "user@127.0.0.1:7717", "127.0.0.2:7717",
	} {
		for _, path := range []string{"/", "/r/" + id1} {
			rec := get(w.handler(), "GET", path, h)
			if rec.Code != http.StatusForbidden {
				t.Errorf("Host %q %s: status %d, want 403", h, path, rec.Code)
			}
			if strings.Contains(rec.Body.String(), "alpha") {
				t.Errorf("Host %q: the page was sent anyway", h)
			}
		}
	}
}

// A page that rebinds a name to 127.0.0.1 reaches the listener with its own name in Host. It must get nothing, over a
// real connection too.
func TestARebindingAttemptOverARealConnectionGetsNothing(t *testing.T) {
	w := newWorld(t)
	ln, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := NewServer(Options{Engine: w.eng, Port: port})
	go srv.Serve(ln)
	defer srv.Close()
	for host, want := range map[string]int{
		fmt.Sprintf("127.0.0.1:%d", port):      200,
		fmt.Sprintf("localhost:%d", port):      200,
		fmt.Sprintf("rebind.example:%d", port): 403,
		"rebind.example":                       403,
	} {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", port), nil)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("Host %q: status %d, want %d", host, resp.StatusCode, want)
		}
		if want == 403 && strings.Contains(string(b), "alpha") {
			t.Errorf("Host %q: got the page", host)
		}
	}
}

func TestListenIsLoopbackOnly(t *testing.T) {
	ln, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if ip := ln.Addr().(*net.TCPAddr).IP; !ip.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Errorf("listening on %v", ip)
	}
}

func TestAPortInUseIsAnError(t *testing.T) {
	ln, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := Listen(ln.Addr().(*net.TCPAddr).Port); err == nil {
		t.Error("a port in use was taken twice")
	}
}

func TestOnlyGetIsAnswered(t *testing.T) {
	w := newWorld(t)
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH", "OPTIONS", "TRACE", "CONNECT"} {
		for _, path := range []string{"/", "/r/" + id1, "/v1/runs/" + id1 + "/cancel"} {
			rec := get(w.handler(), m, path, host)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s: status %d, want 405", m, path, rec.Code)
			}
			if a := rec.Header().Get("Allow"); a != "GET" && a != "GET, HEAD" {
				t.Errorf("%s %s: Allow %q", m, path, a)
			}
		}
	}
	if got := w.eng.runs[1].State; got != api.StateRunning {
		t.Errorf("a request changed the run: %s", got)
	}
}

func TestEveryAnswerHasTheSecurityHeadersAndNoCORS(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct{ method, path, host string }{
		{"GET", "/", host}, {"GET", "/r/" + id1, host}, {"GET", "/nope", host}, {"GET", "/r/" + strings.Repeat("x", 30), host},
		{"POST", "/", host}, {"GET", "/", "evil.example"},
	} {
		h := get(w.handler(), c.method, c.path, c.host).Header()
		if got := h.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%v: Cache-Control %q", c, got)
		}
		csp := h.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'none'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%v: Content-Security-Policy %q lacks %q", c, csp, want)
			}
		}
		if strings.Contains(csp, "script-src") || strings.Contains(csp, "*") {
			t.Errorf("%v: Content-Security-Policy %q is loose", c, csp)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%v: missing nosniff or referrer policy: %v", c, h)
		}
		for k := range h {
			if strings.HasPrefix(strings.ToLower(k), "access-control-") {
				t.Errorf("%v: CORS header %s", c, k)
			}
		}
	}
}

func TestIdsAndPathsThatAreNotARunAreNotFound(t *testing.T) {
	w := newWorld(t)
	for _, path := range []string{
		"/r/", "/r", "/r/" + id1 + "/", "/r/" + id1 + "/x", "/r/unknown", "/r/r-20261208-140000-aaaaaaA", "/r/R-20261208-140000-aaaaaaa",
		"/r/r-20261208-140000-aaaaaaa0", "/r/r-20261208-140000-aaaaaa", "/r/..", "/r/../../etc/passwd", "/r/%2e%2e/%2e%2e/etc/passwd",
		"/r/..%2F..%2Fetc%2Fpasswd", "/r/r-20261208-140000-aaaaaaa%00", "/r/r-20261208-140000-aaaaaaa%2F..%2F..",
		"/r/r-99999999-999999-ddddddd", "/etc/passwd", "/v1/runs", "/v1/hello", "/index.html", "//", "/r/" + id1 + "/..%2f",
	} {
		rec := get(w.handler(), "GET", path, host)
		if rec.Code == 200 {
			t.Errorf("%s: status 200:\n%s", path, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "root:") {
			t.Errorf("%s: a system file was sent", path)
		}
	}
}

// The log directory a run records is checked, and a job's name only ever comes from a progress line that looks like a
// job name, so the page cannot be pointed at another file.
func TestARecordedLogDirOutsideTheRunsOwnIsNeverRead(t *testing.T) {
	w := newWorld(t)
	secretDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(secretDir, "test.log"), []byte("SECRET FILE CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{secretDir, filepath.Join(w.logs, "..", "..", "..", ".."), "/etc", "relative/dir", w.common + "/idem/logs/" + sha + "/x/../../../../.."} {
		w.eng.runs[1].LogDir = dir
		rec := get(w.handler(), "GET", "/r/"+id1, host)
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "SECRET FILE CONTENT") {
			t.Errorf("log dir %q: status %d, or the file was shown", dir, rec.Code)
		}
	}
	// A job name that tries to leave the directory is not a job.
	w.eng.runs[1].LogDir = w.logs
	w.eng.events[id1] = append(w.eng.events[id1], jobEv(id1, 22, "running 1/2 · ../../../../"+filepath.Base(secretDir)+"/test started · 1s in"))
	if err := os.WriteFile(filepath.Join(w.logs, "..", "..", "test.log"), []byte("OUTSIDE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if body := get(w.handler(), "GET", "/r/"+id1, host).Body.String(); strings.Contains(body, "OUTSIDE") || strings.Contains(body, "SECRET") {
		t.Error("a hostile job name read another file")
	}
}

func TestALogThatIsALinkIsNotShown(t *testing.T) {
	w := newWorld(t)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("SECRET FILE CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(w.logs, "test.log")); err != nil {
		t.Skip(err)
	}
	if body := get(w.handler(), "GET", "/r/"+id1, host).Body.String(); strings.Contains(body, "SECRET FILE CONTENT") {
		t.Error("a linked log was followed")
	}
}

func TestALongLineIsCut(t *testing.T) {
	w := newWorld(t)
	w.write(t, "test", strings.Repeat("z", 5000)+"\n")
	body := get(w.handler(), "GET", "/r/"+id1, host).Body.String()
	if strings.Contains(body, strings.Repeat("z", 1500)) {
		t.Error("a line of 5000 characters was shown whole")
	}
}
