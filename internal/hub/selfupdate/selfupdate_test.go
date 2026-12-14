package selfupdate

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/hubtest"
)

var epoch = time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

// script is a Stat that answers from a list, then repeats the last answer.
type script struct {
	mu    sync.Mutex
	steps []result
	calls int
}

type result struct {
	s   Stamp
	err error
}

func (s *script) stat() (Stamp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := min(s.calls, len(s.steps)-1)
	s.calls++
	return s.steps[i].s, s.steps[i].err
}

func (s *script) called() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func stamp(path string, size int64) Stamp {
	return Stamp{Path: path, ModTime: epoch, Size: size}
}

func tick(t *testing.T, clk *hubtest.Clock, d time.Duration) {
	t.Helper()
	for i := 0; i < 500 && clk.Waiting() == 0; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if clk.Waiting() == 0 {
		t.Fatal("the watcher never waited on the clock")
	}
	clk.Advance(d)
}

func TestAChangedBinaryTriggersOnChangeOnce(t *testing.T) {
	clk := hubtest.NewClock(epoch)
	st := &script{steps: []result{
		{s: stamp("/opt/homebrew/Cellar/idem/0.5.0/bin/idem", 100)}, // baseline
		{s: stamp("/opt/homebrew/Cellar/idem/0.5.0/bin/idem", 100)}, // nothing yet
		{s: stamp("/opt/homebrew/Cellar/idem/0.5.1/bin/idem", 100)}, // brew upgrade moved the symlink
	}}
	changed := make(chan struct{}, 2)
	w := &Watcher{Stat: st.stat, Every: 30 * time.Second, Clock: clk, OnChange: func() { changed <- struct{}{} }}
	done := make(chan struct{})
	go func() { w.Run(context.Background()); close(done) }()
	tick(t, clk, 30*time.Second)
	select {
	case <-changed:
		t.Fatal("no change yet, but OnChange ran")
	case <-time.After(30 * time.Millisecond):
	}
	tick(t, clk, 30*time.Second)
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("OnChange did not run for a new binary")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watcher must stop after it reports a change")
	}
	if len(changed) != 0 {
		t.Error("OnChange ran twice")
	}
}

func TestSizeAndTimeChangesCount(t *testing.T) {
	base := stamp("/b/idem", 100)
	for name, next := range map[string]Stamp{
		"size": stamp("/b/idem", 101),
		"time": {Path: "/b/idem", ModTime: epoch.Add(time.Second), Size: 100},
		"path": stamp("/c/idem", 100),
	} {
		if !changed(base, next) {
			t.Errorf("%s: want a change", name)
		}
	}
	if changed(base, stamp("/b/idem", 100)) {
		t.Error("equal stamps are no change")
	}
}

// While brew replaces the files the path may not exist for a moment. That is not a change and not the end.
func TestAStatErrorIsReportedAndWatchingGoesOn(t *testing.T) {
	clk := hubtest.NewClock(epoch)
	st := &script{steps: []result{
		{s: stamp("/b/idem", 1)},
		{err: errors.New("no such file")},
		{s: stamp("/b/idem", 2)},
	}}
	changed := make(chan struct{}, 1)
	var errs []error
	var mu sync.Mutex
	w := &Watcher{Stat: st.stat, Every: 30 * time.Second, Clock: clk, OnChange: func() { changed <- struct{}{} },
		OnError: func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() }}
	go w.Run(context.Background())
	tick(t, clk, 30*time.Second)
	for i := 0; i < 500 && st.called() < 2; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	select {
	case <-changed:
		t.Fatal("an error must not count as a change")
	case <-time.After(30 * time.Millisecond):
	}
	tick(t, clk, 30*time.Second)
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("watching must go on after an error")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(errs) != 1 {
		t.Errorf("errors reported: %v", errs)
	}
}

// The hub names its binary by a path. If that file is gone, brew removed or replaced it, and launchd will start
// whatever the path holds next, so the hub should finish and leave.
func TestAMissingBinaryCountsAsAChange(t *testing.T) {
	clk := hubtest.NewClock(epoch)
	st := &script{steps: []result{
		{s: stamp("/b/idem", 1)},
		{err: &os.PathError{Op: "stat", Path: "/b/idem", Err: fs.ErrNotExist}},
	}}
	changed := make(chan struct{}, 1)
	go (&Watcher{Stat: st.stat, Every: 30 * time.Second, Clock: clk, OnChange: func() { changed <- struct{}{} }}).Run(context.Background())
	tick(t, clk, 30*time.Second)
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("a vanished binary must trigger OnChange")
	}
}

// After `brew upgrade` the link names the removed version's directory, so the stat fails with "no such file". That is
// the change the watcher is looking for: it triggers OnChange and is not reported as an error. A missing file before
// any baseline is still reported.
func TestAMissingBinaryIsNotReportedAsAnError(t *testing.T) {
	gone := &os.PathError{Op: "lstat", Path: "/opt/homebrew/Caskroom/idem/0.5.0", Err: fs.ErrNotExist}
	run := func(steps []result, ticks int) (changed bool, errs []error) {
		clk := hubtest.NewClock(epoch)
		st := &script{steps: steps}
		var mu sync.Mutex
		done := make(chan struct{})
		w := &Watcher{Stat: st.stat, Every: 30 * time.Second, Clock: clk,
			OnChange: func() { mu.Lock(); changed = true; mu.Unlock() },
			OnError:  func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() }}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { w.Run(ctx); close(done) }()
		for i := 0; i < ticks; i++ {
			tick(t, clk, 30*time.Second)
			for j := 0; j < 500 && st.called() < i+2; j++ {
				time.Sleep(2 * time.Millisecond)
			}
		}
		cancel()
		<-done
		mu.Lock()
		defer mu.Unlock()
		return changed, append([]error(nil), errs...)
	}
	t.Run("after the baseline", func(t *testing.T) {
		changed, errs := run([]result{{s: stamp("/b/idem", 1)}, {err: gone}}, 1)
		if !changed || len(errs) != 0 {
			t.Errorf("changed %v, errors %v: want a change and no error", changed, errs)
		}
	})
	t.Run("before any baseline", func(t *testing.T) {
		changed, errs := run([]result{{err: gone}, {err: gone}}, 1)
		if changed || len(errs) != 2 {
			t.Errorf("changed %v, errors %v: want no change and both reported", changed, errs)
		}
	})
}

func TestRunStopsWithTheContext(t *testing.T) {
	clk := hubtest.NewClock(epoch)
	st := &script{steps: []result{{s: stamp("/b/idem", 1)}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		(&Watcher{Stat: st.stat, Every: time.Second, Clock: clk, OnChange: func() { t.Error("changed") }}).Run(ctx)
		close(done)
	}()
	for i := 0; i < 500 && clk.Waiting() == 0; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

func TestExecStatFollowsTheSymlinkLikeBrewUpgrade(t *testing.T) {
	dir := t.TempDir()
	v1, v2 := filepath.Join(dir, "idem-0.5.0"), filepath.Join(dir, "idem-0.5.1")
	for _, p := range []string{v1, v2} {
		if err := os.WriteFile(p, []byte("binary "+p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "idem")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}
	stat := ExecStat(link)
	s1, err := stat()
	if err != nil {
		t.Fatal(err)
	}
	if evaluated, _ := filepath.EvalSymlinks(v1); s1.Path != evaluated {
		t.Errorf("path %q, want the resolved %q", s1.Path, evaluated)
	}
	s1b, _ := stat()
	if changed(s1, s1b) {
		t.Error("nothing moved, yet a change was seen")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v2, link); err != nil {
		t.Fatal(err)
	}
	s2, err := stat()
	if err != nil {
		t.Fatal(err)
	}
	if !changed(s1, s2) {
		t.Error("the symlink moved to a new binary; that must be a change")
	}
}

func TestExecStatOfAMissingFileIsAnError(t *testing.T) {
	if _, err := ExecStat(filepath.Join(t.TempDir(), "gone"))(); err == nil {
		t.Fatal("want an error")
	}
}
