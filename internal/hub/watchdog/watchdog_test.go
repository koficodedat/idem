package watchdog

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/hubtest"
)

var epoch = time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

type exits struct {
	mu    sync.Mutex
	codes []int
	dumps int
	ch    chan int
}

func newExits() *exits { return &exits{ch: make(chan int, 4)} }

func (e *exits) exit(code int) {
	e.mu.Lock()
	e.codes = append(e.codes, code)
	e.mu.Unlock()
	e.ch <- code
}

func (e *exits) dump() {
	e.mu.Lock()
	e.dumps++
	e.mu.Unlock()
}

func newDog(clk *hubtest.Clock, e *exits) *Dog {
	return &Dog{Timeout: 60 * time.Second, Every: 5 * time.Second, Clock: clk, Dump: e.dump, Exit: e.exit}
}

func TestAProgressStampKeepsTheDogQuiet(t *testing.T) {
	clk, e := hubtest.NewClock(epoch), newExits()
	d := newDog(clk, e)
	d.Stamp()
	for i := 0; i < 5; i++ {
		clk.Advance(50 * time.Second)
		d.Stamp()
		if d.Check() {
			t.Fatal("stalled although progress was stamped")
		}
	}
	if len(e.codes) != 0 || e.dumps != 0 {
		t.Errorf("exits %v dumps %d", e.codes, e.dumps)
	}
}

func TestNoProgressInSixtySecondsDumpsAndExitsWithTwo(t *testing.T) {
	clk, e := hubtest.NewClock(epoch), newExits()
	d := newDog(clk, e)
	d.Stamp()
	clk.Advance(59 * time.Second)
	if d.Check() {
		t.Fatal("59 seconds is inside the limit")
	}
	clk.Advance(2 * time.Second)
	if !d.Check() {
		t.Fatal("61 seconds without progress must trip the dog")
	}
	if len(e.codes) != 1 || e.codes[0] != 2 {
		t.Errorf("exit codes %v, want [2]", e.codes)
	}
	if e.dumps != 1 {
		t.Errorf("goroutines dumped %d times, want once, before the exit", e.dumps)
	}
}

// The dump goes to the log, and a log that blocks must not keep the hub alive: the dog gives the dump a short time,
// then exits anyway.
func TestADumpThatBlocksDoesNotKeepTheHubFromExiting(t *testing.T) {
	clk := hubtest.NewClock(epoch)
	e := newExits()
	block := make(chan struct{})
	defer close(block)
	d := newDog(clk, e)
	d.Dump = func() { <-block }
	d.DumpLimit = 50 * time.Millisecond
	d.Stamp()
	clk.Advance(61 * time.Second)
	go d.Check()
	select {
	case c := <-e.ch:
		if c != ExitCode {
			t.Errorf("exit code %d", c)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the dog never exited while its dump was blocked")
	}
}

func TestTheDogWatchesOnItsOwnClock(t *testing.T) {
	clk, e := hubtest.NewClock(epoch), newExits()
	d := newDog(clk, e)
	d.Stamp()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	waitTimer(t, clk)
	clk.Advance(61 * time.Second) // the timer fires and the check sees 61 s of silence
	select {
	case code := <-e.ch:
		if code != 2 {
			t.Errorf("exit %d, want 2", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run loop never tripped")
	}
}

func TestRunStopsWhenTheContextEnds(t *testing.T) {
	clk, e := hubtest.NewClock(epoch), newExits()
	d := newDog(clk, e)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	waitTimer(t, clk)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if len(e.codes) != 0 {
		t.Errorf("a stopped dog exited with %v", e.codes)
	}
}

func waitTimer(t *testing.T, clk *hubtest.Clock) {
	t.Helper()
	for i := 0; i < 500 && clk.Waiting() == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if clk.Waiting() == 0 {
		t.Fatal("the loop never waited on the clock")
	}
}

func TestDumpGoroutinesWritesStacks(t *testing.T) {
	var b bytes.Buffer
	DumpGoroutines(&b)
	if !bytes.Contains(b.Bytes(), []byte("goroutine ")) || !bytes.Contains(b.Bytes(), []byte("TestDumpGoroutinesWritesStacks")) {
		t.Errorf("dump lacks stacks: %.200s", b.String())
	}
}
