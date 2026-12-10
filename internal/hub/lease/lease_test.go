package lease

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
	"github.com/koficodedat/idem/internal/sched"
)

// notes collects what the gate says to the person.
type notes struct {
	mu sync.Mutex
	s  []string
}

func (n *notes) say(m string) { n.mu.Lock(); n.s = append(n.s, m); n.mu.Unlock() }
func (n *notes) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.s...)
}

func opts(sock string, n *notes) Options {
	return Options{
		Client: client.Options{Socket: sock}, Connect: 300 * time.Millisecond, Label: "lock", Cwd: os.TempDir(), Version: "0.5.0",
		PID: os.Getpid(), Note: n.say, Retry: 10 * time.Millisecond,
	}
}

func sockIn(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "il")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return filepath.Join(d, "hub.sock")
}

func until(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	end := time.Now().Add(within)
	for time.Now().Before(end) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func held(h *hubrig.Hub) int { return len(h.Engine.Leases().Leases) }

func TestLeaseLivesUntilReleased(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{})
	var n notes
	g := Open(context.Background(), opts(h.Sock, &n))
	if g == nil {
		t.Fatal("the hub answered and the gate is nil")
	}
	release, err := g.Lease(context.Background(), "e2e", sched.Heavy, 2<<30, nil)
	if err != nil || release == nil {
		t.Fatalf("lease: %v %v", release != nil, err)
	}
	ls := h.Engine.Leases().Leases
	if len(ls) != 1 || ls[0].Class != api.LeaseHeavy || ls[0].Version != "0.5.0" || ls[0].PID != os.Getpid() || ls[0].Mem != 2<<30 || ls[0].Command != "lock e2e" {
		t.Fatalf("leases %+v", ls)
	}
	start := time.Now()
	release()
	release() // more than once is fine
	until(t, "the hub to free the lease", time.Second, func() bool { return held(h) == 0 })
	if d := time.Since(start); d > time.Second {
		t.Errorf("freed after %v", d)
	}
	if len(n.all()) != 0 {
		t.Errorf("a plain lease said %v", n.all())
	}
}

func TestLightLeaseIsRecordedAndFreed(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Fair: true})
	var n notes
	g := Open(context.Background(), opts(h.Sock, &n))
	release, err := g.Lease(context.Background(), "unit", sched.Light, 1<<30, nil)
	if err != nil || release == nil {
		t.Fatalf("%v", err)
	}
	if ls := h.Engine.Leases().Leases; len(ls) != 1 || ls[0].Class != api.LeaseLight {
		t.Errorf("leases %+v", ls)
	}
	release()
	until(t, "the lease to be freed", time.Second, func() bool { return held(h) == 0 })
}

// Two heavy commands through one hub run one after the other.
func TestTwoHeavyLeasesSerialize(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Fair: true})
	var n notes
	g := Open(context.Background(), opts(h.Sock, &n))
	first, err := g.Lease(context.Background(), "a", sched.Heavy, 0, nil)
	if err != nil || first == nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var told []string
	got := make(chan func(), 1)
	go func() {
		r, _ := g.Lease(context.Background(), "b", sched.Heavy, 0, func(why string) { mu.Lock(); told = append(told, why); mu.Unlock() })
		got <- r
	}()
	until(t, "the second lease to be queued", time.Second, func() bool {
		ls := h.Engine.Leases().Leases
		return len(ls) == 2 && ls[1].State == api.LeaseQueued
	})
	select {
	case <-got:
		t.Fatal("the second heavy lease was granted while the first held the lane")
	case <-time.After(100 * time.Millisecond):
	}
	mu.Lock()
	if len(told) == 0 {
		t.Error("the waiting command was not told why it waits")
	}
	mu.Unlock()
	first()
	select {
	case second := <-got:
		if second == nil {
			t.Fatal("the second lease fell back to the file queue")
		}
		second()
	case <-time.After(3 * time.Second):
		t.Fatal("the second heavy lease was not granted after the first was released")
	}
}

func TestCancelledWhileWaitingLeavesTheLine(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Fair: true})
	var n notes
	g := Open(context.Background(), opts(h.Sock, &n))
	first, _ := g.Lease(context.Background(), "a", sched.Heavy, 0, nil)
	defer first()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := g.Lease(ctx, "b", sched.Heavy, 0, nil); errc <- err }()
	until(t, "the second lease to be queued", time.Second, func() bool { return held(h) == 2 })
	cancel()
	select {
	case err := <-errc:
		if err == nil {
			t.Error("a cancelled wait returned no error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a cancelled wait did not return")
	}
	until(t, "the cancelled lease to leave", time.Second, func() bool { return held(h) == 1 })
}

// The held command keeps running when the hub restarts: the lease is asked for again in the background, and nothing
// stops the command.
func TestHubRestartWhileHeldAsksAgain(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Fair: true})
	var n notes
	g := Open(context.Background(), opts(h.Sock, &n))
	release, err := g.Lease(context.Background(), "e2e", sched.Heavy, 0, nil)
	if err != nil || release == nil {
		t.Fatal(err)
	}
	h.Restart(t)
	until(t, "the lease to come back on the new hub", 3*time.Second, func() bool { return held(h) == 1 })
	if ls := h.Engine.Leases().Leases; ls[0].State != api.LeaseGranted {
		t.Errorf("the new hub holds %+v", ls)
	}
	release()
	until(t, "the lease to be freed", time.Second, func() bool { return held(h) == 0 })
	if len(n.all()) == 0 {
		t.Error("the person was told nothing about the hub restart")
	}
}

// The hub never comes back: the command is left alone, and release still returns at once.
func TestHubGoneForGoodNeverKillsTheHolder(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{})
	var n notes
	g := Open(context.Background(), opts(h.Sock, &n))
	release, err := g.Lease(context.Background(), "e2e", sched.Heavy, 0, nil)
	if err != nil || release == nil {
		t.Fatal(err)
	}
	h.Stop()
	time.Sleep(100 * time.Millisecond) // a few failed tries
	done := make(chan struct{})
	go func() { release(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("release hung while the hub was gone")
	}
	if c := len(n.all()); c != 1 {
		t.Errorf("told %d times %v, want once", c, n.all())
	}
}

// Every way the hub can be unusable leaves the caller on the file store, with no error and no output.
func TestFallbackWhenTheHubIsNotUsable(t *testing.T) {
	t.Run("no socket", func(t *testing.T) {
		var n notes
		if g := Open(context.Background(), opts(sockIn(t), &n)); g != nil {
			t.Error("a gate for a socket that is not there")
		}
		if len(n.all()) != 0 {
			t.Errorf("said %v", n.all())
		}
	})
	t.Run("stale socket", func(t *testing.T) {
		sock := sockIn(t)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close() // the file stays, nobody listens
		var n notes
		if g := Open(context.Background(), opts(sock, &n)); g != nil {
			t.Error("a gate for a stale socket")
		}
	})
	t.Run("wedged hub", func(t *testing.T) {
		sock := sockIn(t)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close() // accepted, never answered
			}
		}()
		var n notes
		o := opts(sock, &n)
		start := time.Now()
		if g := Open(context.Background(), o); g != nil {
			t.Error("a gate for a wedged hub")
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("took %v to give up on a wedged hub; the budget is %v", d, o.Connect)
		}
	})
	t.Run("protocol mismatch", func(t *testing.T) {
		sock := sockIn(t)
		serve(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(api.Hello{Proto: api.Proto + 1, Version: "9.0.0"})
		}))
		var n notes
		if g := Open(context.Background(), opts(sock, &n)); g != nil {
			t.Error("a gate for a hub of another protocol")
		}
		if len(n.all()) != 0 {
			t.Errorf("said %v", n.all())
		}
	})
	t.Run("hub older than leases", func(t *testing.T) {
		sock := sockIn(t)
		serve(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/hello" {
				_ = json.NewEncoder(w).Encode(api.Hello{Proto: api.Proto, Version: "0.4.9"})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(api.ErrorBody{Error: "no such endpoint", Code: api.CodeBadRequest})
		}))
		var n notes
		g := Open(context.Background(), opts(sock, &n))
		if g == nil {
			t.Fatal("hello answered, so the gate exists")
		}
		release, err := g.Lease(context.Background(), "e2e", sched.Heavy, 0, nil)
		if err != nil || release != nil {
			t.Errorf("an old hub must leave the caller on the file store: release %v, err %v", release != nil, err)
		}
		if len(n.all()) != 0 {
			t.Errorf("said %v", n.all())
		}
	})
}

// A frame the client does not know, after `granted`, is not the end of the lease: a newer hub may send more. Only the end
// of the stream (or an explicit `end` frame) is.
func TestUnknownFramesAfterGrantedDoNotEndTheLease(t *testing.T) {
	sock := sockIn(t)
	var mu sync.Mutex
	asked := 0
	hold := make(chan struct{})
	serve(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/hello" {
			_ = json.NewEncoder(w).Encode(api.Hello{Proto: api.Proto, Version: "0.5.0"})
			return
		}
		mu.Lock()
		asked++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		l, _ := json.Marshal(api.Lease{ID: "l-1", State: api.LeaseGranted})
		_, _ = w.Write([]byte("event: granted\ndata: " + string(l) + "\n\n"))
		fl.Flush()
		_, _ = w.Write([]byte("event: from-the-future\ndata: {\"x\":1}\n\n"))
		fl.Flush()
		select {
		case <-hold:
		case <-r.Context().Done():
		}
	}))
	defer close(hold)
	var n notes
	g := Open(context.Background(), opts(sock, &n))
	release, err := g.Lease(context.Background(), "e2e", sched.Heavy, 0, nil)
	if err != nil || release == nil {
		t.Fatalf("lease: %v", err)
	}
	time.Sleep(300 * time.Millisecond) // many retry periods
	mu.Lock()
	got := asked
	mu.Unlock()
	if got != 1 || len(n.all()) != 0 {
		t.Errorf("the hub was asked %d times and the person told %v: an unknown frame ended the lease", got, n.all())
	}
	release()
}

// The hub goes away while the command waits for its turn: nothing has started, so the caller is told once and goes on with
// the file queue.
func TestHubDyingBeforeTheGrantFallsBackToTheFiles(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Fair: true})
	holder := h.Engine.OpenLease(api.LeaseRequest{Command: "lock x", Cwd: "/w/x", Class: api.LeaseHeavy, Version: "0.5.0"}, api.RepoRef{CommonDir: "/w/x/.git", Name: "x"})
	defer holder.Close()
	var n notes
	g := Open(context.Background(), opts(h.Sock, &n))
	type res struct {
		rel func()
		err error
	}
	got := make(chan res, 1)
	go func() { r, err := g.Lease(context.Background(), "e2e", sched.Heavy, 0, nil); got <- res{r, err} }()
	until(t, "the lease to queue", 2*time.Second, func() bool { _, w := h.Engine.HeavyLane(); return len(w) == 1 })
	h.Stop()
	select {
	case r := <-got:
		if r.rel != nil || r.err != nil {
			t.Errorf("release %v, err %v: want nil, nil (the file queue)", r.rel != nil, r.err)
		}
		if msgs := n.all(); len(msgs) != 1 || !strings.Contains(msgs[0], "file queue") {
			t.Errorf("the person was told %v, want one line about the file queue", msgs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Lease did not return after the hub stopped")
	}
}

// A hub that is full (429) is one more way the hub is not usable: the files take over, silently.
func TestHubAtItsCapLeavesTheCallerOnTheFiles(t *testing.T) {
	sock := sockIn(t)
	serve(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/hello" {
			_ = json.NewEncoder(w).Encode(api.Hello{Proto: api.Proto, Version: "0.5.0"})
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(api.ErrorBody{Error: "full", Code: api.CodeBusy})
	}))
	var n notes
	g := Open(context.Background(), opts(sock, &n))
	release, err := g.Lease(context.Background(), "e2e", sched.Heavy, 0, nil)
	if err != nil || release != nil || len(n.all()) != 0 {
		t.Errorf("release %v, err %v, said %v", release != nil, err, n.all())
	}
}

func serve(t *testing.T, sock string, h http.Handler) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: h}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
}

// helper process: holds a lease until it is killed.
func TestMain(m *testing.M) {
	if sock := os.Getenv("IDEM_LEASE_HELPER_SOCK"); sock != "" {
		g := Open(context.Background(), Options{Client: client.Options{Socket: sock}, Connect: time.Second, Label: "lock", Cwd: os.TempDir(),
			Version: "0.5.0", PID: os.Getpid(), Retry: 10 * time.Millisecond})
		if g == nil {
			os.Exit(3)
		}
		release, err := g.Lease(context.Background(), "e2e", sched.Heavy, 0, nil)
		if err != nil || release == nil {
			os.Exit(4)
		}
		os.Stdout.WriteString("held\n")
		select {} // hold until killed
	}
	os.Exit(m.Run())
}

// A client that is killed outright (no release, no cleanup) frees its lease within a second: the hub sees the
// connection close, and there is no pid to go stale.
func TestKilledClientFreesTheLeaseAtOnce(t *testing.T) {
	h := hubrig.Start(t, hubrig.Options{Fair: true})
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "IDEM_LEASE_HELPER_SOCK="+h.Sock)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	buf := make([]byte, 5)
	if _, err := out.Read(buf); err != nil || string(buf) != "held\n" {
		t.Fatalf("the helper did not take a lease: %q %v", buf, err)
	}
	if held(h) != 1 {
		t.Fatalf("%d leases held, want 1", held(h))
	}
	start := time.Now()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	until(t, "the killed client's lease to be freed", time.Second, func() bool { return held(h) == 0 })
	if d := time.Since(start); d > time.Second {
		t.Errorf("freed after %v", d)
	}
}
