package ui

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestPlainGolden(t *testing.T) {
	var buf bytes.Buffer
	v := New(&buf) // a bytes.Buffer is not a terminal
	if _, ok := v.(*Plain); !ok {
		t.Fatalf("non-terminal got %T", v)
	}
	v.Header("idem 0.1.0 · beta @ 3f1c2ab · linux/arm64")
	v.Started("install")
	v.Done(Job{Name: "install", OK: true, Duration: 14200 * time.Millisecond})
	v.Done(Job{Name: "build", OK: true, Duration: 9400 * time.Millisecond, Detail: "dist/ sha256:51e2…"})
	v.Waiting("e2e", "waiting for e2e (alpha @ 1234567, 40s)")
	v.Done(Job{Name: "e2e", Duration: 41300 * time.Millisecond, Reason: "exit code 1", LogTail: []string{"Error: boom"}, LogPath: "/x/e2e.log"})
	v.Done(Job{Name: "deploy", Skipped: true, Reason: "needs e2e"})
	v.Done(Job{Name: "audit", OK: true, Live: true, Duration: 4 * time.Second})
	v.Footer("idem: FAILED in 70.0s")
	v.Close()
	want := `idem 0.1.0 · beta @ 3f1c2ab · linux/arm64
  ✓ install         14.2s
  ✓ build            9.4s  dist/ sha256:51e2…
  · e2e: waiting for e2e (alpha @ 1234567, 40s)
  ✗ e2e             41.3s  (exit code 1)
    Error: boom
    log: /x/e2e.log
  - deploy          skipped  (needs e2e)
  ✓ audit            4.0s  live
idem: FAILED in 70.0s
`
	if buf.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", buf.String(), want)
	}
}

// A job the run stopped (never started, or cancelled) is not shown as failed and shows no log.
func TestStoppedJobIsNeitherFailedNorGivenALog(t *testing.T) {
	var buf bytes.Buffer
	v := New(&buf)
	v.Done(Job{Name: "b", Stopped: true, Reason: "run stopped: queue limit", LogTail: []string{"noise"}, LogPath: "/x/b.log"})
	v.Close()
	want := "  – b                0.0s  (run stopped: queue limit)\n"
	if buf.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", buf.String(), want)
	}
}

func TestTTYPrintsDoneLinesAndClearsSpinner(t *testing.T) {
	var buf bytes.Buffer
	v := newTTY(&buf, false)
	v.Started("unit")
	time.Sleep(250 * time.Millisecond)
	v.Done(Job{Name: "unit", OK: true, Duration: time.Second})
	v.Close()
	out := buf.String()
	if !strings.Contains(out, "unit 0.") || !strings.Contains(out, "✓ unit") {
		t.Errorf("spinner or done line missing: %q", out)
	}
	if !strings.HasSuffix(out, "\n") {
		t.Errorf("spinner line left behind: %q", out)
	}
}

// A job a clock stopped is not failed, but it may be hung: its log tail and path stay, under a "–" mark.
func TestTooSlowJobKeepsItsLog(t *testing.T) {
	var buf bytes.Buffer
	v := New(&buf)
	v.Done(Job{Name: "e2e", Stopped: true, TooSlow: true, Reason: "timed out after 8m0s, not tested: ran 8m0s",
		LogTail: []string{"waiting for server"}, LogPath: "/x/e2e.log"})
	v.Close()
	want := "  – e2e              0.0s  (timed out after 8m0s, not tested: ran 8m0s)\n    waiting for server\n    log: /x/e2e.log\n"
	if buf.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", buf.String(), want)
	}
}
