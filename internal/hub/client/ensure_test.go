package client

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// fakeRunner stands in for launchctl. Tests never run the real one. On a call it can start a hub, like launchd does.
type fakeRunner struct {
	mu     sync.Mutex
	calls  [][]string
	err    error
	onCall func()
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) error {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string{name}, args...))
	f.mu.Unlock()
	if f.onCall != nil {
		f.onCall()
	}
	return f.err
}

func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func ensureOpts(sock string, r Runner, start []string) EnsureOptions {
	return EnsureOptions{Options: fast(sock), Runner: r, Start: start, Wait: 400 * time.Millisecond, Poll: 10 * time.Millisecond}
}

var kick = []string{"launchctl", "kickstart", "gui/501/dev.idem.hub"}

func TestEnsureWithAHubUpNeverStartsAnything(t *testing.T) {
	h := startHub(t, "0.5.0")
	r := &fakeRunner{}
	c, _, err := Ensure(context.Background(), ensureOpts(h.sock, r, kick))
	if err != nil || c == nil {
		t.Fatalf("got %v", err)
	}
	if r.count() != 0 {
		t.Errorf("runner called %d times for a hub that is up", r.count())
	}
}

func TestEnsureFailsClosedWhenThereIsNothingToStart(t *testing.T) {
	r := &fakeRunner{}
	_, _, err := Ensure(context.Background(), ensureOpts(sockPath(t), r, nil))
	de := as[*DownError](t, err)
	mustContain(t, de.Error(), "not running", "not gated", "idem hub start", "idem hub install", "IDEM_SYNC=1 git push")
	if r.count() != 0 {
		t.Error("with no start command nothing may run")
	}
}

func TestEnsureKicksTheServiceOnceAndWaitsForTheHub(t *testing.T) {
	sock := sockPath(t)
	r := &fakeRunner{}
	r.onCall = func() { // launchd starts the hub a moment after the kickstart
		go func() {
			time.Sleep(80 * time.Millisecond)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/hello", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(api.Hello{Proto: api.Proto, Version: "0.5.0", PID: 9})
			})
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return
			}
			go (&http.Server{Handler: mux}).Serve(ln)
			t.Cleanup(func() { ln.Close() })
		}()
	}
	c, res, err := Ensure(context.Background(), ensureOpts(sock, r, kick))
	if err != nil || c == nil || res.Hello.PID != 9 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if r.count() != 1 {
		t.Fatalf("runner called %d times, want once", r.count())
	}
	if got := r.calls[0]; len(got) != 3 || got[0] != "launchctl" || got[1] != "kickstart" || got[2] != "gui/501/dev.idem.hub" {
		t.Errorf("command %v", got)
	}
}

func TestEnsureGivesUpAfterTheWaitAndKicksOnlyOnce(t *testing.T) {
	r := &fakeRunner{}
	start := time.Now()
	_, _, err := Ensure(context.Background(), ensureOpts(sockPath(t), r, kick))
	as[*DownError](t, err)
	if r.count() != 1 {
		t.Errorf("runner called %d times, want exactly once", r.count())
	}
	if d := time.Since(start); d < 300*time.Millisecond || d > 3*time.Second {
		t.Errorf("waited %v, want about the 400ms Wait", d)
	}
}

func TestEnsureReportsAFailedKickstart(t *testing.T) {
	r := &fakeRunner{err: errors.New("launchctl: Could not find service")}
	o := ensureOpts(sockPath(t), r, kick)
	o.Wait = 50 * time.Millisecond
	_, _, err := Ensure(context.Background(), o)
	de := as[*DownError](t, err)
	mustContain(t, de.Error(), "Could not find service")
}

func TestEnsureDoesNotKickAWedgedHub(t *testing.T) {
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
			t.Cleanup(func() { c.Close() })
		}
	}()
	r := &fakeRunner{}
	_, _, err = Ensure(context.Background(), ensureOpts(sock, r, kick))
	de := as[*DownError](t, err)
	if !de.Wedged {
		t.Error("the error must say the hub is wedged")
	}
	mustContain(t, de.Error(), "not answering", "idem hub restart")
	if r.count() != 0 {
		t.Error("kickstart does nothing to a running process; a wedged hub needs a restart, not a kick")
	}
}

// The service starts, accepts connections, and never answers hello: the final error must say "restart", not "start".
func TestEnsureSaysWedgedWhenTheStartedHubNeverAnswers(t *testing.T) {
	sock := sockPath(t)
	r := &fakeRunner{}
	r.onCall = func() {
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { c.Close() })
			}
		}()
	}
	_, _, err := Ensure(context.Background(), ensureOpts(sock, r, kick))
	de := as[*DownError](t, err)
	if !de.Wedged {
		t.Error("the last probe was a hub that accepts and does not answer: Wedged must be set")
	}
	mustContain(t, de.Error(), "idem hub restart")
}

// Wait bounds the whole thing, including a hello that is slow to answer.
func TestEnsureWaitBoundsASlowHello(t *testing.T) {
	sock := sockPath(t)
	r := &fakeRunner{}
	r.onCall = func() {
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { c.Close() })
			}
		}()
	}
	o := ensureOpts(sock, r, kick)
	o.HelloTimeout = 5 * time.Second
	o.Wait = 200 * time.Millisecond
	start := time.Now()
	_, _, err := Ensure(context.Background(), o)
	as[*DownError](t, err)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Ensure took %v with Wait=200ms: the hello timeout must not outlast Wait", d)
	}
}

func TestEnsureReturnsAProtocolErrorAsIs(t *testing.T) {
	sock := sockPath(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/hello", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Hello{Proto: api.Proto + 1})
	})
	serve(t, sock, mux)
	r := &fakeRunner{}
	_, _, err := Ensure(context.Background(), ensureOpts(sock, r, kick))
	as[*ProtoError](t, err)
	if r.count() != 0 {
		t.Error("a hub that is up must not be kicked")
	}
}

func TestEnsureStopsWhenTheContextEnds(t *testing.T) {
	r := &fakeRunner{}
	o := ensureOpts(sockPath(t), r, kick)
	o.Wait = 10 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := Ensure(ctx, o)
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("got %v after %v", err, time.Since(start))
	}
}
