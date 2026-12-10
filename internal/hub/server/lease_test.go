package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// leaseStream is a lease request in flight: the response, a reader for its frames, and the way to hang up.
type leaseStream struct {
	t      *testing.T
	resp   *http.Response
	frames chan sseFrame
	cancel context.CancelFunc
}

func openLease(t *testing.T, base string, req api.LeaseRequest) *leaseStream {
	t.Helper()
	body, _ := json.Marshal(req)
	ctx, cancel := context.WithCancel(context.Background())
	hr, _ := http.NewRequestWithContext(ctx, "POST", base+"/v1/leases", bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(hr)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	s := &leaseStream{t: t, resp: resp, frames: make(chan sseFrame, 16), cancel: cancel}
	go func() {
		defer close(s.frames)
		sc := bufio.NewScanner(resp.Body)
		var cur sseFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur.data != "" {
					s.frames <- cur
				}
				cur = sseFrame{}
			case strings.HasPrefix(line, "event: "):
				cur.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	t.Cleanup(cancel)
	return s
}

func (s *leaseStream) next() sseFrame {
	s.t.Helper()
	select {
	case f, ok := <-s.frames:
		if !ok {
			s.t.Fatal("the lease stream ended")
		}
		return f
	case <-time.After(5 * time.Second):
		s.t.Fatal("no frame from the lease stream")
	}
	return sseFrame{}
}

func (s *leaseStream) hangUp() { s.cancel(); s.resp.Body.Close() }

func lightReq() api.LeaseRequest {
	return api.LeaseRequest{Command: "lock docs: make", Cwd: "/w/alpha", Class: api.LeaseLight, Mem: 1 << 30, PID: 99, Version: "0.5.0"}
}

func leaseCount(r *rig) int { return len(r.eng.Leases().Leases) }

func untilLeases(t *testing.T, r interface{ Leases() api.LeaseList }, want int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if len(r.Leases().Leases) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d leases listed, want %d", len(r.Leases().Leases), want)
}

func TestLeaseIsGrantedAndLivesWhileTheConnectionDoes(t *testing.T) {
	r := newRig(t)
	ts := httptest.NewServer(r.handler)
	t.Cleanup(ts.Close) // runs after the clients hang up: Close waits for open requests
	s := openLease(t, ts.URL, lightReq())
	if ct := s.resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	f := s.next()
	if f.name != api.LeaseGrantedEvent {
		t.Fatalf("first frame %+v, want granted", f)
	}
	var got api.Lease
	if err := json.Unmarshal([]byte(f.data), &got); err != nil || got.State != api.LeaseGranted || got.Repo != "alpha" || got.Version != "0.5.0" {
		t.Errorf("granted frame %q: %+v %v", f.data, got, err)
	}
	if n := leaseCount(r); n != 1 {
		t.Fatalf("%d leases held, want 1", n)
	}
	start := time.Now()
	s.hangUp()
	untilLeases(t, r.eng, 0)
	if d := time.Since(start); d > time.Second {
		t.Errorf("the lease took %v to be freed after the client hung up", d)
	}
}

// The hub logs the idem version of every lease: the log is the record that no old binary asks any more.
func TestEveryLeaseIsLoggedWithTheHoldersVersion(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	var lines []string
	srv := New(Options{Engine: r.eng, Resolver: fakeResolver{}, Version: "0.5.0", Poll: 2 * time.Millisecond,
		Logf: func(f string, a ...any) { mu.Lock(); lines = append(lines, fmt.Sprintf(f, a...)); mu.Unlock() }})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	for _, v := range []string{"0.4.0", ""} {
		q := lightReq()
		q.Version = v
		s := openLease(t, ts.URL, q)
		s.next()
		s.hangUp()
	}
	untilLeases(t, r.eng, 0)
	time.Sleep(20 * time.Millisecond) // the ended lines come just after the lease is freed
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(lines, "\n")
	for _, want := range []string{"idem 0.4.0", "idem unknown", "granted", "ended"} {
		if !strings.Contains(all, want) {
			t.Errorf("the log lacks %q:\n%s", want, all)
		}
	}
}

func TestListLeases(t *testing.T) {
	r := newRig(t)
	ts := httptest.NewServer(r.handler)
	t.Cleanup(ts.Close)
	s := openLease(t, ts.URL, lightReq())
	s.next()
	rec := r.call("GET", "/v1/leases", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	list := decode[api.LeaseList](t, rec)
	if list.Hub != "0.5.0" || len(list.Leases) != 1 || list.Leases[0].Command != "lock docs: make" || len(list.Seen) != 1 {
		t.Errorf("list %+v", list)
	}
}

func TestBadLeaseRequestsAreRefused(t *testing.T) {
	r := newRig(t)
	for name, mut := range map[string]func(*api.LeaseRequest){
		"unknown class": func(q *api.LeaseRequest) { q.Class = "medium" },
		"relative cwd":  func(q *api.LeaseRequest) { q.Cwd = "alpha" },
		"no command":    func(q *api.LeaseRequest) { q.Command = "" },
		"negative mem":  func(q *api.LeaseRequest) { q.Mem = -1 },
		"long version":  func(q *api.LeaseRequest) { q.Version = strings.Repeat("9", 100) },
	} {
		q := lightReq()
		mut(&q)
		if rec := r.call("POST", "/v1/leases", q); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := r.call("POST", "/v1/leases", "{nope"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad json: %d", rec.Code)
	}
	if n := leaseCount(r); n != 0 {
		t.Errorf("%d leases left behind by refused requests", n)
	}
}

func TestDrainingHubTakesNoNewLeases(t *testing.T) {
	r := newRig(t)
	r.srv.Drain()
	rec := r.call("POST", "/v1/leases", lightReq())
	if rec.Code != http.StatusServiceUnavailable || decode[api.ErrorBody](t, rec).Code != api.CodeDraining {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

// A repo the hub cannot read still gets a lease: the holder's directory stands in for its repo.
func TestLeaseFromADirectoryThatIsNotARepo(t *testing.T) {
	r := newRig(t)
	ts := httptest.NewServer(r.handler)
	t.Cleanup(ts.Close)
	q := lightReq()
	q.Cwd = "/tmp/not-a-repo"
	s := openLease(t, ts.URL, q)
	s.next()
	if l := r.eng.Leases().Leases; len(l) != 1 || l[0].Repo != "not-a-repo" {
		t.Errorf("leases %+v", l)
	}
}

// fairHub is a server on a hub with a heavy lane, over a real socket-less test server.
func fairHub(t *testing.T) (*core.Engine, *httptest.Server) {
	t.Helper()
	clk := hubtest.NewClock(epoch)
	eng := core.New(core.Options{
		Store: hubtest.NewMemStore(), Worker: hubtest.NewWorker(), Poster: &hubtest.GitHub{Clock: clk}, Clock: clk,
		Settings: policy.Settings{Cap: 6, Fair: true}, Spawn: (&hubtest.Spawner{}).Spawn,
	})
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := New(Options{Engine: eng, Resolver: fakeResolver{}, Version: "0.5.0", Poll: 2 * time.Millisecond})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return eng, ts
}

func heavyReq() api.LeaseRequest {
	q := lightReq()
	q.Class = api.LeaseHeavy
	return q
}

func TestSecondHeavyLeaseQueuesUntilTheFirstHangsUp(t *testing.T) {
	eng, ts := fairHub(t)
	first := openLease(t, ts.URL, heavyReq())
	if f := first.next(); f.name != api.LeaseGrantedEvent {
		t.Fatalf("first lease: %+v", f)
	}
	second := openLease(t, ts.URL, heavyReq())
	f := second.next()
	var q api.Lease
	if f.name != api.LeaseQueuedEvent || json.Unmarshal([]byte(f.data), &q) != nil || q.State != api.LeaseQueued || q.Place != 1 {
		t.Fatalf("second lease should be told it is queued at place 1: %+v", f)
	}
	select {
	case g := <-second.frames:
		t.Fatalf("the second lease was told %+v while the first held the lane", g)
	case <-time.After(60 * time.Millisecond):
	}
	first.hangUp()
	if g := second.next(); g.name != api.LeaseGrantedEvent {
		t.Fatalf("after the first hung up: %+v", g)
	}
	second.hangUp()
	untilLeases(t, eng, 0)
}

// A client that hangs up while it waits leaves the line, and the lease behind it is not held back.
func TestHangingUpWhileQueuedLeavesTheLine(t *testing.T) {
	eng, ts := fairHub(t)
	first := openLease(t, ts.URL, heavyReq())
	first.next()
	second := openLease(t, ts.URL, heavyReq())
	second.next()
	third := openLease(t, ts.URL, heavyReq())
	third.next()
	second.hangUp()
	untilLeases(t, eng, 2)
	first.hangUp()
	g := third.next()
	if g.name == api.LeaseQueuedEvent { // told its place moved up first
		g = third.next()
	}
	if g.name != api.LeaseGrantedEvent {
		t.Fatalf("third: %+v", g)
	}
}

// At the cap the hub answers 429 with words the person can read, and holds nothing for the refused request.
func TestLeaseRequestPastTheCapIsRefusedWith429(t *testing.T) {
	eng, ts := fairHub(t)
	for i := 0; i < core.MaxLeases; i++ {
		l, err := eng.AcquireLease(lightReq(), api.RepoRef{CommonDir: "/w/alpha/.git", Name: "alpha"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(l.Close)
	}
	body, _ := json.Marshal(lightReq())
	resp, err := http.Post(ts.URL+"/v1/leases", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var eb api.ErrorBody
	_ = json.NewDecoder(resp.Body).Decode(&eb)
	if resp.StatusCode != http.StatusTooManyRequests || eb.Code != api.CodeBusy || !strings.Contains(eb.Error, "scheduler's files") {
		t.Errorf("%d %+v", resp.StatusCode, eb)
	}
	if n := len(eng.Leases().Leases); n != core.MaxLeases {
		t.Errorf("%d leases, want %d", n, core.MaxLeases)
	}
}

// rawLease opens a lease request by hand, so the body can be sent in odd ways.
func rawLease(t *testing.T, ts *httptest.Server, head, body string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("POST /v1/leases HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n" + head + "\r\n" + body)); err != nil {
		t.Fatal(err)
	}
	return conn
}

// A body that never ends (chunked, no last chunk) must not leave the lease held after the client is gone: the hub reads
// the whole body before it opens the lease, or does not wait for the end of it at all.
func TestUnterminatedBodyDoesNotLeakALease(t *testing.T) {
	eng, ts := fairHub(t)
	body, _ := json.Marshal(heavyReq())
	conn := rawLease(t, ts, "Transfer-Encoding: chunked\r\n", fmt.Sprintf("%x\r\n%s\r\n", len(body), body))
	time.Sleep(300 * time.Millisecond)
	if n := len(eng.Leases().Leases); n != 0 {
		t.Fatalf("%d lease(s) opened before the request body ended", n)
	}
	conn.Close()
	time.Sleep(1500 * time.Millisecond)
	if n := len(eng.Leases().Leases); n != 0 {
		t.Errorf("%d lease(s) held 1.5 s after the client's connection closed", n)
	}
}

// The same with a body padded with white space after the request, past what the decoder's first read takes.
func TestPaddedBodyDoesNotLeakALease(t *testing.T) {
	eng, ts := fairHub(t)
	body, _ := json.Marshal(heavyReq())
	b := string(body) + strings.Repeat(" ", 8192)
	conn := rawLease(t, ts, "Content-Length: "+strconv.Itoa(len(b))+"\r\n", b)
	untilLeases(t, eng, 1)
	conn.Close()
	time.Sleep(1500 * time.Millisecond)
	if n := len(eng.Leases().Leases); n != 0 {
		t.Errorf("%d lease(s) held 1.5 s after the client's connection closed", n)
	}
}

// What the lease stream needs from the wire: an abrupt close of the connection (a killed client) frees the lease too.
func TestKilledClientFreesTheLease(t *testing.T) {
	eng, ts := fairHub(t)
	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(heavyReq())
	req := "POST /v1/leases HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + string(body)
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	untilLeases(t, eng, 1)
	start := time.Now()
	conn.Close()
	untilLeases(t, eng, 0)
	if d := time.Since(start); d > time.Second {
		t.Errorf("freed after %v", d)
	}
}
