package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// sseFrame is one event of a text/event-stream body.
type sseFrame struct{ name, data string }

func readFrames(t *testing.T, body *bufio.Scanner) []sseFrame {
	t.Helper()
	var out []sseFrame
	var cur sseFrame
	for body.Scan() {
		line := body.Text()
		switch {
		case line == "":
			if cur.data != "" {
				out = append(out, cur)
			}
			cur = sseFrame{}
		case strings.HasPrefix(line, "event: "):
			cur.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.data = strings.TrimPrefix(line, "data: ")
		}
	}
	return out
}

func TestEventsStreamUntilTheOutcomeIsDecided(t *testing.T) {
	r := newRig(t)
	a := r.submit(shaA, "feature-x")
	ts := httptest.NewServer(r.handler)
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/v1/runs/" + a.Run.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	go r.finish()
	frames := readFrames(t, bufio.NewScanner(resp.Body))
	if len(frames) < 2 {
		t.Fatalf("frames: %+v", frames)
	}
	last := frames[len(frames)-1]
	if last.name != "end" {
		t.Fatalf("the stream must end with an end frame, got %+v", last)
	}
	var end api.Run
	if err := json.Unmarshal([]byte(last.data), &end); err != nil || end.Outcome != api.OutcomePass {
		t.Fatalf("end frame: %v %s", err, last.data)
	}
	var first api.Event
	if err := json.Unmarshal([]byte(frames[0].data), &first); err != nil || first.RunID != a.Run.ID {
		t.Fatalf("first frame: %v %s", err, frames[0].data)
	}
	if frames[0].name != "" && frames[0].name != "event" {
		t.Errorf("event frames carry no custom name, got %q", frames[0].name)
	}
}

func TestEventsOfAFinishedRunReplayAndEnd(t *testing.T) {
	r := newRig(t)
	a := r.submit(shaA, "feature-x")
	r.finish()
	ts := httptest.NewServer(r.handler)
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/v1/runs/" + a.Run.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	frames := readFrames(t, bufio.NewScanner(resp.Body))
	if len(frames) < 3 || frames[len(frames)-1].name != "end" {
		t.Fatalf("frames: %+v", frames)
	}
}

func TestEventsOfAnUnknownRun(t *testing.T) {
	r := newRig(t)
	if rec := r.call("GET", "/v1/runs/r-nope/events", nil); rec.Code != http.StatusNotFound {
		t.Errorf("code %d", rec.Code)
	}
}

// A hook that is killed hangs up; the hub must stop following the run for it.
func TestEventsStopWhenTheReaderHangsUp(t *testing.T) {
	r := newRig(t)
	r.eng.Pause() // the run never finishes
	a := r.submit(shaA, "feature-x")
	ts := httptest.NewServer(r.handler)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/v1/runs/"+a.Run.ID+"/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	resp.Body.Close()
	closed := make(chan struct{})
	go func() { ts.Close(); close(closed) }() // Close waits for every handler to return
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the events handler kept running after the reader left")
	}
}
