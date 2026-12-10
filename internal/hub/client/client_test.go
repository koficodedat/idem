package client

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

const sha1x = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestNoSocketIsATypedError(t *testing.T) {
	_, err := Dial(context.Background(), fast(sockPath(t)))
	as[*NoSocketError](t, err)
	if !IsDown(err) {
		t.Error("no socket is a hub that is down")
	}
}

func TestAStaleSocketFileIsATypedError(t *testing.T) {
	sock := sockPath(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close() // the file stays and nobody listens
	_, err = Dial(context.Background(), fast(sock))
	as[*StaleSocketError](t, err)
	if !IsDown(err) {
		t.Error("a stale socket is a hub that is down")
	}
}

// A hub that takes the connection and never answers is wedged. It is told apart from a dead one by the timeout on
// hello (plan 3.4).
func TestAHubThatNeverAnswersHelloIsWedged(t *testing.T) {
	sock := sockPath(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() }) // hold it open, say nothing
		}
	}()
	start := time.Now()
	c, err := Dial(context.Background(), fast(sock))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Hello(context.Background())
	as[*WedgedError](t, err)
	if !IsDown(err) {
		t.Error("a wedged hub is down for the hook")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("hello took %v; the timeout did not apply", d)
	}
}

func TestHelloDefaultTimeoutIsTwoSeconds(t *testing.T) {
	if got := (Options{}).helloTimeout(); got != 2*time.Second {
		t.Errorf("default hello timeout %v, want 2s", got)
	}
	if got := (Options{}).dialTimeout(); got != 2*time.Second {
		t.Errorf("default dial timeout %v, want 2s", got)
	}
}

func TestWrongProtocolIsRefused(t *testing.T) {
	sock := sockPath(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/hello", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Hello{Proto: api.Proto + 1, Version: "9.0.0"})
	})
	serve(t, sock, mux)
	_, _, err := Connect(context.Background(), fast(sock))
	pe := as[*ProtoError](t, err)
	if pe.Hub != api.Proto+1 || pe.Client != api.Proto {
		t.Errorf("proto error: %+v", pe)
	}
	if IsDown(err) {
		t.Error("a hub of another protocol is up, not down")
	}
	mustContain(t, err.Error(), "brew upgrade")
}

func TestHelloReturnsTheHubAndNoNoticeWhenVersionsMatch(t *testing.T) {
	h := startHub(t, "0.5.0")
	c, res, err := Connect(context.Background(), fast(h.sock))
	if err != nil {
		t.Fatal(err)
	}
	_ = c
	if res.Hello.PID != 77 || res.Hello.Version != "0.5.0" || res.Notice != "" {
		t.Errorf("hello: %+v", res)
	}
}

func TestANewerCLIGetsOneLineAboutAnOlderHub(t *testing.T) {
	h := startHub(t, "0.5.0")
	o := fast(h.sock)
	o.Version = "0.5.1"
	_, res, err := Connect(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Notice != "the hub runs 0.5.0, this is 0.5.1: it restarts itself when idle" {
		t.Errorf("notice %q", res.Notice)
	}
}

func TestSkew(t *testing.T) {
	for _, c := range []struct{ hub, cli, want string }{
		{"0.5.0", "0.5.1", "the hub runs 0.5.0, this is 0.5.1: it restarts itself when idle"},
		{"0.5.0", "0.5.0", ""},
		{"0.5.1", "0.5.0", ""}, // an older CLI against a newer hub works
		{"0.9.0", "0.10.0", "the hub runs 0.9.0, this is 0.10.0: it restarts itself when idle"},
		{"0.0.0-dev", "0.5.0", ""}, // a development hub is not compared
		{"0.5.0", "0.0.0-dev", ""},
		{"", "0.5.0", ""},
		{"v0.5.0", "0.5.1", "the hub runs 0.5.0, this is 0.5.1: it restarts itself when idle"},
	} {
		if got := Skew(c.hub, c.cli); got != c.want {
			t.Errorf("Skew(%q, %q) = %q, want %q", c.hub, c.cli, got, c.want)
		}
	}
}

func TestSubmitGetListCancelAndQueue(t *testing.T) {
	h := startHub(t, "0.5.0")
	ctx := context.Background()
	c, _, err := Connect(ctx, fast(h.sock))
	if err != nil {
		t.Fatal(err)
	}
	h.eng.Pause()
	resp, err := c.Submit(ctx, api.SubmitRequest{RepoPath: "/w/alpha", Sha: sha1x, Ref: "refs/heads/x"})
	if err != nil || resp.Run.Sha != sha1x || resp.Position != 1 {
		t.Fatalf("submit: %+v, %v", resp, err)
	}
	got, err := c.Get(ctx, resp.Run.ID)
	if err != nil || got.ID != resp.Run.ID {
		t.Fatalf("get: %+v, %v", got, err)
	}
	list, err := c.List(ctx, "/w/alpha", sha1x[:7])
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %+v, %v", list, err)
	}
	q, err := c.Queue(ctx)
	if err != nil || len(q.Queued) != 1 {
		t.Fatalf("queue: %+v, %v", q, err)
	}
	hl, err := c.Health(ctx)
	if err != nil || hl.Queued != 1 {
		t.Fatalf("health: %+v, %v", hl, err)
	}
	cancelled, err := c.Cancel(ctx, resp.Run.ID)
	if err != nil || cancelled.Outcome != api.OutcomeCancelled {
		t.Fatalf("cancel: %+v, %v", cancelled, err)
	}
	if err := c.Landed(ctx, sha1x); err != nil {
		t.Errorf("landed: %v", err)
	}
	if err := c.BranchDeleted(ctx, "/w/alpha", "refs/heads/x"); err != nil {
		t.Errorf("branch deleted: %v", err)
	}
}

func TestErrorsCarryTheHubsReason(t *testing.T) {
	h := startHub(t, "0.5.0")
	ctx := context.Background()
	c, _, err := Connect(ctx, fast(h.sock))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Submit(ctx, api.SubmitRequest{RepoPath: "/w/alpha", Sha: strings.Repeat("c", 40), Ref: "refs/heads/x"})
	se := as[*StatusError](t, err)
	if !se.Refused() || se.Code != 422 || !strings.Contains(se.Error(), "not in this repository") {
		t.Errorf("refusal: %+v / %v", se, err)
	}
	_, err = c.Get(ctx, "r-nope")
	if se := as[*StatusError](t, err); !se.NotFound() {
		t.Errorf("unknown run: %+v", se)
	}
	_, err = c.Submit(ctx, api.SubmitRequest{RepoPath: "relative", Sha: sha1x, Ref: "refs/heads/x"})
	if se := as[*StatusError](t, err); se.Code != 400 || se.Refused() {
		t.Errorf("bad request: %+v", se)
	}
}

func TestDrainingIsReported(t *testing.T) {
	sock := sockPath(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/runs", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(503)
		_ = json.NewEncoder(w).Encode(api.ErrorBody{Error: "restarting", Code: api.CodeDraining})
	})
	serve(t, sock, mux)
	c, err := Dial(context.Background(), fast(sock))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Submit(context.Background(), api.SubmitRequest{})
	if se := as[*StatusError](t, err); !se.Draining() {
		t.Errorf("draining: %+v", se)
	}
}

func TestEventsStreamToTheEndFrame(t *testing.T) {
	h := startHub(t, "0.5.0")
	ctx := context.Background()
	c, _, err := Connect(ctx, fast(h.sock))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Submit(ctx, api.SubmitRequest{RepoPath: "/w/alpha", Sha: sha1x, Ref: "refs/heads/x"})
	if err != nil {
		t.Fatal(err)
	}
	go h.finishRuns(t)
	var seen []api.Event
	end, err := c.Events(ctx, resp.Run.ID, func(e api.Event) { seen = append(seen, e) })
	if err != nil {
		t.Fatal(err)
	}
	if end.Outcome != api.OutcomePass || len(seen) < 2 {
		t.Errorf("end %+v after %d events", end, len(seen))
	}
}

func TestEventsStopWhenTheContextEnds(t *testing.T) {
	h := startHub(t, "0.5.0")
	ctx, cancel := context.WithCancel(context.Background())
	c, _, err := Connect(ctx, fast(h.sock))
	if err != nil {
		t.Fatal(err)
	}
	h.eng.Pause()
	resp, err := c.Submit(ctx, api.SubmitRequest{RepoPath: "/w/alpha", Sha: sha1x, Ref: "refs/heads/x"})
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	_, err = c.Events(ctx, resp.Run.ID, func(api.Event) {})
	if err == nil {
		t.Fatal("a stream cut by the caller must return an error")
	}
}

func TestEventsOfAHubThatDiesMidStreamAreAnError(t *testing.T) {
	sock := sockPath(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs/{id}/events", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"run_id\":\"r-1\",\"kind\":\"note\",\"text\":\"hi\"}\n\n"))
	})
	serve(t, sock, mux)
	c, err := Dial(context.Background(), fast(sock))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Events(context.Background(), "r-1", func(api.Event) {})
	if err == nil || !strings.Contains(err.Error(), "ended before") {
		t.Fatalf("want a stream-ended error, got %v", err)
	}
}

func mustContain(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("%q does not contain %q", s, p)
		}
	}
}
