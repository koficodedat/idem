package runlog

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

var t0 = time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

func job(sec int, text string) api.Event {
	return api.Event{Time: t0.Add(time.Duration(sec) * time.Second), Kind: api.EventJob, Text: text}
}

// The jobs of a run are read from the progress lines the worker writes: when each started, how it ended and how long it
// took.
func TestJobsFollowTheProgressLines(t *testing.T) {
	evs := []api.Event{
		{Time: t0, Kind: api.EventState, Text: "queued"},
		job(1, "idem 0.5.0 · alpha @ aaaaaaa · linux/arm64"),
		job(2, "waiting · lint: memory: 2 GiB are not free"),
		job(3, "running 0/3 · lint started · 1s in"),
		job(4, "running 0/3 · test started · 2s in"),
		job(9, "running 1/3 · lint passed in 6s · 8s in"),
		job(10, "running 1/3 · build started · 9s in"),
		job(12, "running 2/3 · test failed in 8s · 11s in"),
		job(13, "uncommitted notes that name no job"),
	}
	got := Jobs(evs)
	want := []Job{
		{Name: "lint", State: StatePassed, Started: t0.Add(3 * time.Second), Took: "6s"},
		{Name: "test", State: StateFailed, Started: t0.Add(4 * time.Second), Took: "8s"},
		{Name: "build", State: StateRunning, Started: t0.Add(10 * time.Second)},
	}
	if len(got) != len(want) {
		t.Fatalf("jobs %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("job %d is %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestAJobThatOnlyWaitsIsListedAsWaiting(t *testing.T) {
	got := Jobs([]api.Event{job(1, "waiting · e2e: heavy lane behind alpha build @ 3f1c2ab (2m10s)")})
	if len(got) != 1 || got[0].Name != "e2e" || got[0].State != StateWaiting || !strings.HasPrefix(got[0].Why, "heavy lane behind") {
		t.Errorf("jobs %+v", got)
	}
}

func TestOnlyJobEventsCount(t *testing.T) {
	got := Jobs([]api.Event{{Time: t0, Kind: api.EventNote, Text: "running 1/1 · evil started · 1s in"}})
	if len(got) != 0 {
		t.Errorf("a note became a job: %+v", got)
	}
}

func TestADirMustBeTheRunsOwnLogDir(t *testing.T) {
	common := "/w/alpha/.git"
	own := common + "/idem/logs/" + sha + "/20261208-140000-ab12"
	run := func(dir string) api.Run {
		return api.Run{ID: "r-20261208-140000-aaaaaaa", Sha: sha, Repo: api.RepoRef{CommonDir: common}, LogDir: dir}
	}
	if d, ok := Dir(run(own)); !ok || d != own {
		t.Errorf("own log dir refused: %q %v", d, ok)
	}
	for name, dir := range map[string]string{
		"empty":         "",
		"relative":      "idem/logs/" + sha + "/x",
		"elsewhere":     "/tmp/logs/" + sha + "/x",
		"another sha":   common + "/idem/logs/" + strings.Repeat("b", 40) + "/x",
		"another repo":  "/w/beta/.git/idem/logs/" + sha + "/x",
		"traversal":     common + "/idem/logs/" + sha + "/../../../../../../etc",
		"parent":        common + "/idem/logs/" + sha,
		"deeper":        own + "/artifacts",
		"odd name":      common + "/idem/logs/" + sha + "/a b",
		"dot":           common + "/idem/logs/" + sha + "/.",
		"unclean":       common + "/idem/logs/" + sha + "//x",
		"trailing dots": common + "/idem/logs/" + sha + "/x/..",
	} {
		if d, ok := Dir(run(dir)); ok {
			t.Errorf("%s: %q was taken as %q", name, dir, d)
		}
	}
}

func TestPathRefusesNamesThatAreNotJobs(t *testing.T) {
	dir := t.TempDir()
	if p, err := Path(dir, "lint"); err != nil || p != filepath.Join(dir, "lint.log") {
		t.Errorf("a job name was refused: %q %v", p, err)
	}
	for _, name := range []string{"", "../x", "a/b", "/etc/passwd", "..", ".", "A", "a.b", "-a", "a b", "a\x00b", "lint.log/../../x"} {
		if p, err := Path(dir, name); err == nil {
			t.Errorf("job name %q gave %q", name, p)
		}
	}
}

// A log that is a link out of the directory is not followed.
func TestTailDoesNotFollowALinkOutOfTheLogDir(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("not for the page\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "lint.log")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if out, err := Tail(dir, "lint", Limit); err == nil || strings.Contains(out, "not for the page") {
		t.Errorf("followed a link: %q %v", out, err)
	}
	// A log directory that is itself a link elsewhere is not followed either.
	link := filepath.Join(t.TempDir(), "logs")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "lint.log"), []byte("elsewhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := Tail(link, "lint", Limit); err == nil || strings.Contains(out, "elsewhere") {
		t.Errorf("followed a log dir that is a link: %q %v", out, err)
	}
}

func TestTailKeepsTheEndOfALongLogAndWholeLines(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; b.Len() < 3*Limit; i++ {
		b.WriteString("line number ")
		b.WriteString(strings.Repeat("x", i%40))
		b.WriteString("\n")
	}
	b.WriteString("the last line\n")
	if err := os.WriteFile(filepath.Join(dir, "lint.log"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := Tail(dir, "lint", Limit)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > Limit {
		t.Errorf("tail is %d bytes, the limit is %d", len(out), Limit)
	}
	if !strings.HasSuffix(out, "the last line\n") {
		t.Errorf("tail ends %q", out[max(0, len(out)-30):])
	}
	if !strings.HasPrefix(out, "line number ") {
		t.Errorf("tail starts in the middle of a line: %q", out[:30])
	}
}

func TestTailOfAShortLogIsTheWholeLog(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lint.log"), []byte("a\nb\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := Tail(dir, "lint", Limit); err != nil || out != "a\nb\n" {
		t.Errorf("%q %v", out, err)
	}
	if _, err := Tail(dir, "nojob", Limit); !os.IsNotExist(err) {
		t.Errorf("a missing log: %v", err)
	}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// A cursor gives the lines a log gained since it last looked, whole lines only, until the job is over.
func TestACursorFollowsALogAndHoldsBackAHalfLine(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "lint.log")
	c := &Cursor{Dir: dir, Job: "lint"}
	if _, err := c.Next(false); !os.IsNotExist(err) {
		t.Fatalf("a log that is not there yet: %v", err)
	}
	appendTo(t, log, "one\ntwo\nthr")
	if got, err := c.Next(false); err != nil || got != "one\ntwo\n" {
		t.Fatalf("first read %q, %v", got, err)
	}
	if got, _ := c.Next(false); got != "" {
		t.Errorf("a read with nothing new gave %q", got)
	}
	appendTo(t, log, "ee\n\x1b[31mfour\x1b[0m\n")
	if got, _ := c.Next(false); got != "three\nfour\n" {
		t.Errorf("second read %q", got)
	}
	appendTo(t, log, "no newline at the end")
	if got, _ := c.Next(false); got != "" {
		t.Errorf("a half line was given early: %q", got)
	}
	if got, _ := c.Next(true); got != "no newline at the end\n" {
		t.Errorf("the last read of a finished job: %q", got)
	}
}

// Looking at a long log for the first time starts near its end.
func TestACursorStartsNearTheEndOfALongLog(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; i < 5000; i++ {
		b.WriteString("old line of the log\n")
	}
	b.WriteString("the newest line\n")
	appendTo(t, filepath.Join(dir, "lint.log"), b.String())
	c := &Cursor{Dir: dir, Job: "lint", Back: 1000}
	got, err := c.Next(false)
	if err != nil || !strings.HasSuffix(got, "the newest line\n") || len(got) > 1000 || !strings.HasPrefix(got, "old line of the log\n") {
		t.Errorf("%d bytes, %v: %q ...", len(got), err, got[:min(40, len(got))])
	}
}

func TestACursorStartsOverWhenTheLogIsReplaced(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "lint.log")
	c := &Cursor{Dir: dir, Job: "lint"}
	appendTo(t, log, "first attempt line one\nfirst attempt line two\n")
	c.Next(false)
	if err := os.WriteFile(log, []byte("second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.Next(false); got != "second\n" {
		t.Errorf("after the log was replaced: %q", got)
	}
}

func TestACursorRefusesALinkAndABadJobName(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "lint.log")); err != nil {
		t.Skip(err)
	}
	if got, err := (&Cursor{Dir: dir, Job: "lint"}).Next(true); err == nil || got != "" {
		t.Errorf("followed a link: %q, %v", got, err)
	}
	if got, err := (&Cursor{Dir: dir, Job: "../x"}).Next(true); err == nil || got != "" {
		t.Errorf("read a bad job name: %q, %v", got, err)
	}
}

func TestCleanStripsTerminalCodesAndCapsLines(t *testing.T) {
	in := "\x1b[31mred\x1b[0m text\n" +
		"\x1b]0;a title\x07after title\n" +
		"progress 10%\rprogress 100%\n" +
		"bell\x07 and \x00 nul\n" +
		"windows line\r\n" +
		strings.Repeat("y", MaxLine+500) + "\n" +
		"bad \xff utf8\n"
	out := Clean(in)
	for _, bad := range []string{"\x1b", "\x07", "\x00", "\r", "\xff", "a title", "progress 10%"} {
		if strings.Contains(out, bad) {
			t.Errorf("output still has %q: %q", bad, out)
		}
	}
	for _, want := range []string{"red text\n", "after title\n", "progress 100%\n", "bell and  nul\n", "windows line\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q: %q", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if n := len([]rune(line)); n > MaxLine+1 {
			t.Errorf("a line has %d characters, the cap is %d", n, MaxLine)
		}
	}
	if !strings.Contains(out, "…") {
		t.Error("a cut line is not marked")
	}
}

// The checks before the open (Lstat) leave a gap: the file can be swapped for a link or a pipe after them. The open
// itself must refuse a link and must not wait for a writer on a pipe.
func TestOpenFileRefusesALinkAndDoesNotBlockOnAPipe(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.log")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if f, _, err := openFile(link); err == nil {
		f.Close()
		t.Error("a link was opened")
	}
	pipe := filepath.Join(dir, "pipe.log")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		f, _, err := openFile(pipe)
		if err == nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a pipe was opened as a log")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("opening a pipe blocks until a writer comes")
	}
	plain := filepath.Join(dir, "plain.log")
	if err := os.WriteFile(plain, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, size, err := openFile(plain)
	if err != nil || size != 6 {
		t.Fatalf("a plain log: size %d, %v", size, err)
	}
	f.Close()
}
