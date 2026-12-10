package runview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
)

const sha = "3f1c2ab000000000000000000000000000000000"

func run(state api.State, outcome api.Outcome) api.Run {
	return api.Run{ID: "r-1", Sha: sha, Ref: "refs/heads/feature-x", State: state, Outcome: outcome}
}

func TestExitCodes(t *testing.T) {
	for outcome, want := range map[api.Outcome]int{
		api.OutcomePass: 0, api.OutcomeFailure: 1, api.OutcomeNotTested: 3, api.OutcomeError: 3,
		api.OutcomeCancelled: 4, api.OutcomeSuperseded: 4, api.OutcomeNone: 3,
	} {
		if got := Exit(outcome); got != want {
			t.Errorf("Exit(%q) = %d, want %d", outcome, got, want)
		}
	}
}

func TestPushExitHoldsTheThreeAnswersOfAHeldPush(t *testing.T) {
	for outcome, want := range map[api.Outcome]int{
		api.OutcomePass: 0, api.OutcomeFailure: 1, api.OutcomeNotTested: 3, api.OutcomeError: 3,
		api.OutcomeCancelled: 3, api.OutcomeSuperseded: 3,
	} {
		if got := PushExit(outcome); got != want {
			t.Errorf("PushExit(%q) = %d, want %d", outcome, got, want)
		}
	}
}

func TestBlockForAQueuedRun(t *testing.T) {
	r := run(api.StateQueued, "")
	got := Block(api.SubmitResponse{Run: r, Position: 2}, true)
	want := "idem: queued 3f1c2ab (feature-x) · #2 in the queue · run r-1\n" +
		"idem: the push goes ahead; the result arrives as the `idem` status. Follow it: idem wait 3f1c2ab\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestBlockForASubmitWithoutAPush(t *testing.T) {
	got := Block(api.SubmitResponse{Run: run(api.StateQueued, ""), Position: 1}, false)
	if strings.Contains(got, "push goes ahead") || !strings.Contains(got, "idem wait 3f1c2ab") {
		t.Errorf("got %q", got)
	}
}

func TestBlockForARunThatAlreadyStarted(t *testing.T) {
	got := Block(api.SubmitResponse{Run: run(api.StateRunning, "")}, true)
	if !strings.Contains(got, "started 3f1c2ab (feature-x) · running · run r-1") || strings.Contains(got, "#") {
		t.Errorf("got %q", got)
	}
}

func TestBlockForADuplicateAndAWarning(t *testing.T) {
	got := Block(api.SubmitResponse{Run: run(api.StateQueued, ""), Position: 3, Duplicate: true, Warning: "writing the status failed"}, true)
	mustHave(t, got, "3f1c2ab (feature-x) already has run r-1", "#3", "note: writing the status failed")
	done := Block(api.SubmitResponse{Run: run(api.StateDone, api.OutcomePass), Duplicate: true}, true)
	mustHave(t, done, "already has run r-1", "finished, pass")
}

func TestHoldLine(t *testing.T) {
	got := HoldLine(api.SubmitResponse{Run: run(api.StateQueued, ""), Position: 1})
	mustHave(t, got, "holding the push of 3f1c2ab (feature-x)", "#1 in the queue", "run r-1")
	if strings.Contains(got, "paused") {
		t.Errorf("a hub that is well says it is paused: %q", got)
	}
}

// A push held while the hub is paused says why nothing happens, and that it goes on by itself.
func TestHoldLineSaysWhenTheHubIsPaused(t *testing.T) {
	got := HoldLine(api.SubmitResponse{Run: run(api.StateQueued, ""), Position: 1,
		Pause: &api.Pause{Cause: api.PauseDocker, Text: "Docker is not answering"}})
	mustHave(t, got, "holding the push of 3f1c2ab (feature-x)", "paused: Docker is not answering", "starts by itself")
	if strings.Count(got, "\n") != 1 {
		t.Errorf("want two lines, got %q", got)
	}
	// The same words in the block of a push that goes ahead.
	block := Block(api.SubmitResponse{Run: run(api.StateQueued, ""), Position: 1, Pause: &api.Pause{Cause: api.PauseDisk, Text: "low disk (1.4 GiB free)"}}, true)
	mustHave(t, block, "paused: low disk (1.4 GiB free)")
}

func TestVerdictLines(t *testing.T) {
	cases := []struct {
		run  api.Run
		want string
	}{
		{api.Run{ID: "r-1", Sha: sha, Outcome: api.OutcomePass}, "idem: passed 3f1c2ab (run r-1)"},
		{api.Run{ID: "r-1", Sha: sha, Outcome: api.OutcomeFailure, Detail: "failed: e2e"}, "idem: FAILED 3f1c2ab: failed: e2e"},
		{api.Run{ID: "r-1", Sha: sha, Outcome: api.OutcomeNotTested, Detail: "e2e too slow twice"}, "idem: not tested 3f1c2ab: e2e too slow twice"},
		{api.Run{ID: "r-1", Sha: sha, Outcome: api.OutcomeError, Detail: "no image"}, "idem: not tested 3f1c2ab: no image"},
		{api.Run{ID: "r-1", Sha: sha, Outcome: api.OutcomeCancelled, Detail: "cancelled by the owner"}, "idem: cancelled 3f1c2ab: cancelled by the owner"},
		{api.Run{ID: "r-1", Sha: sha, Outcome: api.OutcomeSuperseded, SupersededBy: "9a8b7c6000000000000000000000000000000000"}, "idem: superseded 3f1c2ab by 9a8b7c6"},
	}
	for _, c := range cases {
		if got := Verdict(c.run); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

func TestStillRunningLine(t *testing.T) {
	got := StillRunning(run(api.StateQueued, ""), 4)
	if got != "idem: still running, #4 in the queue; run idem wait 3f1c2ab again" {
		t.Errorf("queued: %q", got)
	}
	got = StillRunning(run(api.StateRunning, ""), 0)
	if got != "idem: still running; run idem wait 3f1c2ab again" {
		t.Errorf("running: %q", got)
	}
}

func TestEventLines(t *testing.T) {
	if got := EventLine(api.Event{Kind: api.EventJob, Text: "e2e started"}); got != "idem: e2e started" {
		t.Errorf("job: %q", got)
	}
	if got := EventLine(api.Event{Kind: api.EventState, State: api.StateRunning}); got != "idem: running" {
		t.Errorf("state without text: %q", got)
	}
	if got := EventLine(api.Event{Kind: api.EventNote}); got != "" {
		t.Errorf("an event with nothing to say must print nothing, got %q", got)
	}
}

func mustHave(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("%q does not contain %q", s, p)
		}
	}
}

// sockServe answers on a short unix socket path until the test ends.
func sockServe(t *testing.T, h http.Handler) string {
	t.Helper()
	d, err := os.MkdirTemp("", "irv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	sock := filepath.Join(d, "hub.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: h}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	return sock
}

func dial(t *testing.T, sock string) *client.Client {
	t.Helper()
	c, err := client.Dial(context.Background(), client.Options{Socket: sock, HelloTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func frame(name string, v any) string {
	b, _ := json.Marshal(v)
	if name != "" {
		return fmt.Sprintf("event: %s\ndata: %s\n\n", name, b)
	}
	return fmt.Sprintf("data: %s\n\n", b)
}

// A stream that stops before the end frame is followed again; the replayed lines are not printed twice.
func TestFollowReconnectsAndSkipsWhatItAlreadyPrinted(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs/{id}/events", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		first := api.Event{Kind: api.EventJob, Text: "one"}
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(frame("", first))) // the hub dies here
			return
		}
		_, _ = w.Write([]byte(frame("", first) + frame("", api.Event{Kind: api.EventJob, Text: "two"}) +
			frame("end", api.Run{ID: "r-1", Outcome: api.OutcomePass})))
	})
	sock := sockServe(t, mux)
	var lines, events []string
	f := &Follower{
		Client: dial(t, sock), Retry: time.Millisecond, Emit: func(s string) { lines = append(lines, s) },
		Reconnect: func(context.Context) (*client.Client, error) { return dial(t, sock), nil },
		OnEvent:   func(ev api.Event) { events = append(events, ev.Text) },
	}
	run, err := f.Follow(context.Background(), "r-1")
	if err != nil || run.Outcome != api.OutcomePass {
		t.Fatalf("got %+v, %v", run, err)
	}
	if strings.Join(lines, "|") != "idem: one|idem: two" {
		t.Errorf("lines %q", lines)
	}
	if strings.Join(events, "|") != "one|two" {
		t.Errorf("OnEvent got %q: each event once, in order", events)
	}
}

func TestFollowGivesUpWhenTheHubDoesNotComeBack(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs/{id}/events", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
	})
	sock := sockServe(t, mux)
	boom := errors.New("the hub is gone")
	f := &Follower{
		Client: dial(t, sock), Retry: time.Millisecond, Emit: func(string) {},
		Reconnect: func(context.Context) (*client.Client, error) { return nil, boom },
	}
	if _, err := f.Follow(context.Background(), "r-1"); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the reconnect error", err)
	}
}

// A hub that keeps answering with a frame the client cannot read would hold a push forever, silently. After a few
// streams in a row that bring nothing new, Follow gives up and says why.
func TestFollowGivesUpAfterStreamsThatBringNothingNew(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs/{id}/events", func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {not json\n\n"))
	})
	sock := sockServe(t, mux)
	f := &Follower{
		Client: dial(t, sock), Retry: time.Millisecond, Emit: func(string) {},
		Reconnect: func(context.Context) (*client.Client, error) { return dial(t, sock), nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := f.Follow(ctx, "r-1")
	if err == nil || ctx.Err() != nil {
		t.Fatalf("Follow must stop by itself, got %v (context: %v)", err, ctx.Err())
	}
	if n := calls.Load(); n != DefaultStalls {
		t.Errorf("%d streams, want %d", n, DefaultStalls)
	}
	mustHave(t, err.Error(), "5 times in a row", "bad event")
}

// Streams that do bring events are progress, however often the hub drops them.
func TestFollowKeepsGoingWhileEachStreamBringsSomethingNew(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs/{id}/events", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		n := int(calls.Add(1))
		for i := 1; i <= n; i++ { // each replay holds one more event than the last, then the stream breaks
			_, _ = w.Write([]byte(frame("", api.Event{Kind: api.EventJob, Text: fmt.Sprint("e", i)})))
		}
		if n == 8 {
			_, _ = w.Write([]byte(frame("end", api.Run{ID: "r-1", Outcome: api.OutcomePass})))
		}
	})
	sock := sockServe(t, mux)
	f := &Follower{
		Client: dial(t, sock), Retry: time.Millisecond, Emit: func(string) {},
		Reconnect: func(context.Context) (*client.Client, error) { return dial(t, sock), nil },
	}
	run, err := f.Follow(context.Background(), "r-1")
	if err != nil || run.Outcome != api.OutcomePass || calls.Load() != 8 {
		t.Fatalf("got %+v, %v after %d streams", run, err, calls.Load())
	}
}

func TestFollowStopsAtOnceForAnUnknownRun(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs/{id}/events", func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(404)
		_ = json.NewEncoder(w).Encode(api.ErrorBody{Error: "no run r-1", Code: api.CodeUnknownRun})
	})
	sock := sockServe(t, mux)
	f := &Follower{
		Client: dial(t, sock), Retry: time.Millisecond, Emit: func(string) {},
		Reconnect: func(context.Context) (*client.Client, error) { return dial(t, sock), nil },
	}
	_, err := f.Follow(context.Background(), "r-1")
	var se *client.StatusError
	if !errors.As(err, &se) || !se.NotFound() || calls.Load() != 1 {
		t.Fatalf("got %v after %d calls", err, calls.Load())
	}
}

func TestFollowEndsWhenTheContextEnds(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	sock := sockServe(t, mux)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	f := &Follower{Client: dial(t, sock), Retry: time.Millisecond, Emit: func(string) {}}
	_, err := f.Follow(ctx, "r-1")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want the deadline", err)
	}
}
