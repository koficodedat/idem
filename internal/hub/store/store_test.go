package store

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "hub")
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return s, root
}

func run(id string) api.Run {
	return api.Run{
		ID: id, Proto: api.Proto, Sha: "3f1c2ab000000000000000000000000000000000", State: api.StateQueued,
		Submitted: time.Date(2026, 12, 8, 14, 15, 2, 0, time.UTC),
	}
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestOpenMakesPrivateDirs(t *testing.T) {
	_, root := open(t)
	for _, d := range []string{"", "runs", "events", "outbox", "quarantine"} {
		if m := mode(t, filepath.Join(root, d)); m != 0o700 {
			t.Errorf("dir %q has mode %o, want 700", d, m)
		}
	}
}

func TestOpenTightensAnExistingLooseDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), "hub")
	if err := os.MkdirAll(filepath.Join(root, "runs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root); err != nil {
		t.Fatal(err)
	}
	if m := mode(t, filepath.Join(root, "runs")); m != 0o700 {
		t.Fatalf("mode %o, want 700", m)
	}
}

func TestSaveWritesPrivateFileAndLoadsBack(t *testing.T) {
	s, root := open(t)
	if err := s.Save(run("r-1")); err != nil {
		t.Fatal(err)
	}
	if m := mode(t, filepath.Join(root, "runs", "r-1.json")); m != 0o600 {
		t.Fatalf("file mode %o, want 600", m)
	}
	runs, bad, err := s.LoadRuns()
	if err != nil || len(bad) != 0 || len(runs) != 1 || runs[0].ID != "r-1" {
		t.Fatalf("runs=%v bad=%v err=%v", runs, bad, err)
	}
}

func TestSaveReplacesAndLeavesNoTempFiles(t *testing.T) {
	s, root := open(t)
	r := run("r-1")
	_ = s.Save(r)
	r.State = api.StateRunning
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
	runs, _, _ := s.LoadRuns()
	if len(runs) != 1 || runs[0].State != api.StateRunning {
		t.Fatalf("got %+v", runs)
	}
	ents, _ := os.ReadDir(filepath.Join(root, "runs"))
	if len(ents) != 1 {
		t.Fatalf("want one file, got %d", len(ents))
	}
}

func TestCreateFailsWhenTheRunExists(t *testing.T) {
	s, _ := open(t)
	if err := s.Create(run("r-1")); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(run("r-1")); !errors.Is(err, ErrExists) {
		t.Fatalf("want ErrExists, got %v", err)
	}
}

func TestSaveRejectsUnsafeIDs(t *testing.T) {
	s, _ := open(t)
	for _, id := range []string{"", "../x", "a/b", ".hidden", "a\x00b"} {
		if err := s.Save(run(id)); err == nil {
			t.Errorf("id %q was accepted", id)
		}
	}
}

func TestLoadQuarantinesCorruptFiles(t *testing.T) {
	s, root := open(t)
	_ = s.Save(run("r-good"))
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(root, "runs", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("r-half.json", `{"id":"r-half","proto":1,"sha":"ab`) // a torn write
	write("r-empty.json", ``)
	write("r-other.json", `{"id":"r-different","proto":1}`) // name and id disagree
	write("notes.txt", `hello`)                             // not ours

	runs, bad, err := s.LoadRuns()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].ID != "r-good" {
		t.Fatalf("runs=%+v", runs)
	}
	if len(bad) != 4 {
		t.Fatalf("want 4 quarantined, got %v", bad)
	}
	left, _ := os.ReadDir(filepath.Join(root, "runs"))
	if len(left) != 1 {
		t.Fatalf("bad files must leave runs/, left: %v", left)
	}
	q, _ := os.ReadDir(filepath.Join(root, "quarantine"))
	if len(q) != 4 {
		t.Fatalf("want 4 files in quarantine/, got %d", len(q))
	}
}

func TestLoadLeavesTempFilesAlone(t *testing.T) {
	s, root := open(t)
	tmp := filepath.Join(root, "outbox", ".tmp-12345") // another writer's file, still being written
	if err := os.WriteFile(tmp, []byte(`{"id":"r-x"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListOutbox(); err != nil {
		t.Fatal(err)
	}
	runs, bad, err := s.LoadRuns()
	if err != nil || len(runs) != 0 || len(bad) != 0 {
		t.Fatalf("runs=%v bad=%v err=%v", runs, bad, err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("listing must not delete a file that is being written: %v", err)
	}
}

func TestCleanTempRemovesLeftoversOfACrashedWrite(t *testing.T) {
	s, root := open(t)
	var tmps []string
	for _, d := range []string{"runs", "outbox", "events"} {
		p := filepath.Join(root, d, ".tmp-999")
		if err := os.WriteFile(p, []byte(`{"id":`), 0o600); err != nil {
			t.Fatal(err)
		}
		tmps = append(tmps, p)
	}
	keep := filepath.Join(root, "runs", "r-1.json")
	_ = s.Save(run("r-1"))
	if err := s.CleanTemp(); err != nil {
		t.Fatal(err)
	}
	for _, p := range tmps {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s was not removed", p)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("a real run file must stay: %v", err)
	}
}

// One goroutine writes and deletes entries while another lists them, the way the flush loop and the engine do.
// Nothing may fail, and nothing may end up in quarantine (a file that vanishes between ReadDir and ReadFile is
// not corrupt). Run with -race.
func TestConcurrentPutListDeleteOnRealDisk(t *testing.T) {
	s, root := open(t)
	var stop atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if _, err := s.ListOutbox(); err != nil {
					t.Errorf("ListOutbox: %v", err)
					return
				}
				if _, _, err := s.LoadRuns(); err != nil {
					t.Errorf("LoadRuns: %v", err)
					return
				}
			}
		}()
	}
	for i := 0; i < 300; i++ {
		e := api.OutboxEntry{ID: "r-x-final-" + strconv.Itoa(i%5), RunID: "r-x", Kind: api.PostFinal, Sha: "abc", State: api.PostSuccess}
		if err := s.PutOutbox(e); err != nil {
			t.Fatalf("PutOutbox %d: %v", i, err)
		}
		if i%3 == 0 {
			if err := s.DeleteOutbox(e.ID); err != nil {
				t.Fatalf("DeleteOutbox %d: %v", i, err)
			}
		}
		if err := s.Save(run("r-" + strconv.Itoa(i%4))); err != nil {
			t.Fatalf("Save %d: %v", i, err)
		}
	}
	stop.Store(true)
	wg.Wait()
	if q, _ := os.ReadDir(filepath.Join(root, "quarantine")); len(q) != 0 {
		t.Fatalf("%d files were quarantined, but nothing was ever corrupt", len(q))
	}
}

func TestLoadRunsAreOrderedBySubmitTimeThenID(t *testing.T) {
	s, _ := open(t)
	a, b, c := run("r-b"), run("r-a"), run("r-c")
	c.Submitted = a.Submitted.Add(-time.Minute)
	for _, r := range []api.Run{a, b, c} {
		_ = s.Save(r)
	}
	runs, _, _ := s.LoadRuns()
	var got []string
	for _, r := range runs {
		got = append(got, r.ID)
	}
	if strings.Join(got, ",") != "r-c,r-a,r-b" {
		t.Fatalf("order %v", got)
	}
}

func TestEventsAppendAndSurviveATornLastLine(t *testing.T) {
	s, root := open(t)
	t0 := time.Date(2026, 12, 8, 14, 15, 2, 0, time.UTC)
	for _, txt := range []string{"one", "two"} {
		if err := s.AppendEvent(api.Event{Time: t0, RunID: "r-1", Kind: api.EventNote, Text: txt}); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(root, "events", "r-1.jsonl")
	if m := mode(t, p); m != 0o600 {
		t.Fatalf("mode %o", m)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString(`{"time":"2026-12-08T14:1`) // crash mid-line
	f.Close()
	evs, err := s.Events("r-1")
	if err != nil || len(evs) != 2 || evs[1].Text != "two" {
		t.Fatalf("evs=%+v err=%v", evs, err)
	}
	if evs, err := s.Events("r-none"); err != nil || len(evs) != 0 {
		t.Fatalf("a run without events: %v %v", evs, err)
	}
}

func TestOutboxPutListDelete(t *testing.T) {
	s, root := open(t)
	e := api.OutboxEntry{ID: "r-1-final-0", RunID: "r-1", Kind: api.PostFinal, Sha: "abc", State: api.PostSuccess}
	if err := s.PutOutbox(e); err != nil {
		t.Fatal(err)
	}
	if m := mode(t, filepath.Join(root, "outbox", "r-1-final-0.json")); m != 0o600 {
		t.Fatalf("mode %o", m)
	}
	e.Attempts = 2
	_ = s.PutOutbox(e)
	got, err := s.ListOutbox()
	if err != nil || len(got) != 1 || got[0].Attempts != 2 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if err := s.DeleteOutbox(e.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteOutbox(e.ID); err != nil {
		t.Fatalf("deleting twice must not fail: %v", err)
	}
	if got, _ := s.ListOutbox(); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestGetOutbox(t *testing.T) {
	s, _ := open(t)
	if _, ok, err := s.GetOutbox("p-1"); ok || err != nil {
		t.Fatalf("a missing entry: ok=%v err=%v", ok, err)
	}
	_ = s.PutOutbox(api.OutboxEntry{ID: "p-1", RunID: "r-1", Attempts: 3})
	got, ok, err := s.GetOutbox("p-1")
	if !ok || err != nil || got.Attempts != 3 {
		t.Fatalf("got=%+v ok=%v err=%v", got, ok, err)
	}
	if _, _, err := s.GetOutbox("../p"); err == nil {
		t.Fatal("an unsafe id must fail")
	}
}

func TestListOutboxQuarantinesCorruptEntries(t *testing.T) {
	s, root := open(t)
	_ = os.WriteFile(filepath.Join(root, "outbox", "p-1.json"), []byte(`{"id":`), 0o600)
	got, err := s.ListOutbox()
	if err != nil || len(got) != 0 {
		t.Fatalf("got=%v err=%v", got, err)
	}
	q, _ := os.ReadDir(filepath.Join(root, "quarantine"))
	if len(q) != 1 {
		t.Fatalf("want 1 quarantined file, got %d", len(q))
	}
}

func TestDeleteRun(t *testing.T) {
	s, _ := open(t)
	_ = s.Save(run("r-1"))
	if err := s.DeleteRun("r-1"); err != nil {
		t.Fatal(err)
	}
	if runs, _, _ := s.LoadRuns(); len(runs) != 0 {
		t.Fatal("run still there")
	}
	if err := s.DeleteRun("r-1"); err != nil {
		t.Fatalf("deleting twice must not fail: %v", err)
	}
}

func TestDeleteEvents(t *testing.T) {
	s, _ := open(t)
	if err := s.AppendEvent(api.Event{RunID: "r-1", Kind: api.EventNote, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEvents("r-1"); err != nil {
		t.Fatal(err)
	}
	if evs, err := s.Events("r-1"); err != nil || len(evs) != 0 {
		t.Errorf("events after delete: %v, %v", evs, err)
	}
	if err := s.DeleteEvents("r-1"); err != nil {
		t.Errorf("deleting a log that is not there is not an error: %v", err)
	}
	if err := s.DeleteEvents("../x"); err == nil {
		t.Error("an unsafe id must be refused")
	}
}

func TestNewRunIDFormat(t *testing.T) {
	at := time.Date(2026, 12, 8, 14, 15, 2, 0, time.FixedZone("x", 3600))
	id, err := NewRunID(at, "3F1C2AB9999999999999999999999999999999999")
	if err != nil {
		t.Fatal(err)
	}
	if id != "r-20261208-131502-3f1c2ab" {
		t.Fatalf("got %q (the time is UTC and the sha is lower case)", id)
	}
	if !regexp.MustCompile(`^r-\d{8}-\d{6}-[0-9a-f]{7}$`).MatchString(id) {
		t.Fatalf("bad format %q", id)
	}
}

func TestNewRunIDRejectsBadShas(t *testing.T) {
	for _, sha := range []string{"", "abc", "zzzzzzzzzz", "../../etc"} {
		if _, err := NewRunID(time.Now(), sha); err == nil {
			t.Errorf("sha %q was accepted", sha)
		}
	}
}
