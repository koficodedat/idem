package sched

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/lock"
)

// The helper process: a re-exec of the test binary that takes tickets and leases in a shared store, so the
// tests exercise real cross-process locking and a real SIGKILL.
func TestMain(m *testing.M) {
	if mode := os.Getenv("IDEM_SCHED_HELPER"); mode != "" {
		helper(mode)
		return
	}
	os.Exit(m.Run())
}

func fastStore(dir string) Store {
	return Store{
		Dir:       dir,
		Spacing:   time.Nanosecond, // two admissions microseconds apart must never meet the spacing wait
		Heartbeat: 20 * time.Millisecond,
		PollMin:   5 * time.Millisecond,
		PollMax:   20 * time.Millisecond,
		Sample:    func(context.Context) (Sample, error) { return Sample{}, nil },
	}
}

// atMost admits while fewer than n leases are held.
func atMost(n int) func(Sample, []Lease) Decision {
	return func(_ Sample, l []Lease) Decision {
		if len(l) >= n {
			return Decision{Kind: KindMem, Why: fmt.Sprintf("%d leases held", len(l))}
		}
		return Decision{OK: true}
	}
}

// park blocks until the process is killed. A bare `select {}` is not enough: once the helper's last timer or goroutine
// is gone, the runtime sees every goroutine asleep and exits the helper with a deadlock error, which makes a live
// holder look dead. Waiting on a signal channel keeps the runtime's signal goroutine alive, so that cannot happen.
func park() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGUSR2)
	<-c
}

func helper(mode string) {
	s := fastStore(os.Getenv("IDEM_SCHED_DIR"))
	me := lock.Holder{PID: os.Getpid(), RunID: fmt.Sprintf("r-%d", os.Getpid()), Repo: "helper"}
	ctx := context.Background()
	tk, err := s.Ticket(ctx, me)
	if err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	if mode == "ticket" { // hold a ticket forever, never admit
		fmt.Println("ticketed")
		park()
	}
	h, err := s.Admit(ctx, tk, Pool{CPU: 1, Mem: 1}, atMost(2), nil)
	if err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	fmt.Println("admitted")
	if mode == "hang" {
		park()
	}
	n := len(s.Leases())
	time.Sleep(60 * time.Millisecond)
	if m := len(s.Leases()); m > n {
		n = m
	}
	h.Release()
	if n > 2 {
		fmt.Println("over", n)
	} else {
		fmt.Println("ok", n)
	}
}

func spawn(t *testing.T, dir, mode string) (*exec.Cmd, *bufio.Scanner) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "IDEM_SCHED_HELPER="+mode, "IDEM_SCHED_DIR="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd, bufio.NewScanner(out)
}

func line(t *testing.T, sc *bufio.Scanner) string {
	t.Helper()
	if !sc.Scan() {
		t.Fatalf("helper ended: %v", sc.Err())
	}
	return sc.Text()
}

func ctxT(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestAdmitOneAndRelease(t *testing.T) {
	s := fastStore(t.TempDir())
	me := lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "a", Sha: "abc"}
	tk, err := s.Ticket(ctxT(t, 5*time.Second), me)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{Mem: 3}, atMost(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	ls := s.Leases()
	if len(ls) != 1 || ls[0].Weight != (Pool{CPU: 1, Mem: 3}) || ls[0].Repo != "a" || ls[0].ID == "" {
		t.Fatalf("leases = %+v", ls)
	}
	h.SetMeasured(Pool{CPU: 1.5, Mem: 2})
	if got := s.Leases()[0].Measured; got != (Pool{CPU: 1.5, Mem: 2}) {
		t.Errorf("measured = %+v", got)
	}
	h.Release()
	h.Release() // twice is harmless
	if n := len(s.Leases()); n != 0 {
		t.Errorf("%d leases after release", n)
	}
	if es, _ := os.ReadDir(s.Dir + "/tickets"); len(es) != 0 {
		t.Errorf("ticket left behind: %v", es)
	}
}

// admitOne admits one lease in a store whose heartbeat is d.
func admitOne(t *testing.T, d time.Duration) (Store, *Handle) {
	t.Helper()
	s := fastStore(t.TempDir())
	s.Heartbeat = d
	tk, err := s.Ticket(ctxT(t, 5*time.Second), lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "a"})
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{}, atMost(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Release)
	return s, h
}

func TestSetMeasuredIsPublishedAtOnce(t *testing.T) {
	s, h := admitOne(t, time.Hour)
	h.SetMeasured(Pool{CPU: 1.5, Mem: 2})
	if got := s.Leases()[0].Measured; got != (Pool{CPU: 1.5, Mem: 2}) {
		t.Errorf("measured = %+v", got)
	}
}

func TestABeatNeverOverwritesANewerMeasurement(t *testing.T) {
	s, h := admitOne(t, time.Millisecond)
	for i := 1; i <= 300; i++ {
		h.SetMeasured(Pool{CPU: float64(i)})
	}
	time.Sleep(20 * time.Millisecond) // several more beats
	if got := s.Leases()[0].Measured.CPU; got != 300 {
		t.Errorf("measured CPU = %v, want 300", got)
	}
}

func TestSetMeasuredAfterReleaseLeavesNoLease(t *testing.T) {
	s, h := admitOne(t, time.Hour)
	h.Release()
	h.SetMeasured(Pool{CPU: 1})
	if n := len(s.Leases()); n != 0 {
		t.Errorf("%d leases after release", n)
	}
	if es, _ := os.ReadDir(s.Dir + "/leases"); len(es) != 0 {
		t.Errorf("files left in leases/: %v", es)
	}
}

func TestAdmitWaitsUntilDecideAllows(t *testing.T) {
	s := fastStore(t.TempDir())
	me := lock.Holder{PID: os.Getpid(), RunID: "r1"}
	first, _ := s.Ticket(ctxT(t, 5*time.Second), me)
	h1, err := s.Admit(ctxT(t, 5*time.Second), first, Pool{}, atMost(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := s.Ticket(ctxT(t, 5*time.Second), lock.Holder{PID: os.Getpid(), RunID: "r2"})
	var notes []string
	var mu sync.Mutex
	done := make(chan error, 1)
	go func() {
		h, err := s.Admit(ctxT(t, 5*time.Second), second, Pool{}, atMost(1), func(m string) { mu.Lock(); notes = append(notes, m); mu.Unlock() })
		if h != nil {
			h.Release() // its heartbeat must not write into the store after the test
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("admitted while a lease was held (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}
	h1.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(strings.Join(notes, "\n"), "1 leases held") {
		t.Errorf("notes = %q", notes)
	}
}

func TestCancelledWaiterLeavesNoTicket(t *testing.T) {
	s := fastStore(t.TempDir())
	hold, _ := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1"})
	h, err := s.Admit(context.Background(), hold, Pool{}, atMost(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	tk, _ := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r2"})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.Admit(ctx, tk, Pool{}, atMost(1), nil); err == nil {
		t.Fatal("admitted")
	}
	if es, _ := os.ReadDir(s.Dir + "/tickets"); len(es) != 0 {
		t.Errorf("tickets left: %v", es)
	}
}

func TestFIFOAcrossRepos(t *testing.T) {
	s := fastStore(t.TempDir())
	repos := []string{"gamma", "delta", "gamma", "beta", "delta", "alpha"}
	var tickets []*Ticket
	for i, r := range repos { // tickets taken in this order
		tk, err := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: fmt.Sprintf("r%d", i), Repo: r})
		if err != nil {
			t.Fatal(err)
		}
		tickets = append(tickets, tk)
	}
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	for i := len(tickets) - 1; i >= 0; i-- { // start the waiters in reverse so scheduling cannot explain the order
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			h, err := s.Admit(ctxT(t, 20*time.Second), tickets[i], Pool{}, atMost(1), nil)
			if err != nil {
				t.Errorf("waiter %d: %v", i, err)
				return
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			h.Release()
		}(i)
	}
	wg.Wait()
	for i, got := range order {
		if got != i {
			t.Fatalf("admission order %v, want 0..5", order)
		}
	}
}

func TestSpacingBetweenAdmissions(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Spacing = 120 * time.Millisecond
	var times []time.Time
	for i := 0; i < 3; i++ {
		tk, _ := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: fmt.Sprintf("r%d", i)})
		h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{}, atMost(9), nil)
		if err != nil {
			t.Fatal(err)
		}
		times = append(times, time.Now())
		defer h.Release()
	}
	for i := 1; i < len(times); i++ {
		if d := times[i].Sub(times[i-1]); d < 100*time.Millisecond {
			t.Errorf("admissions %d and %d only %s apart", i-1, i, d)
		}
	}
}

func TestRegisterTakesALeaseWithoutWaiting(t *testing.T) {
	s := fastStore(t.TempDir())
	h, err := s.Register(lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "a"}, OnHost, Pool{CPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	ls := s.Leases()
	if len(ls) != 1 || ls[0].Place != OnHost {
		t.Fatalf("leases = %+v", ls)
	}
	h.Release()
	if len(s.Leases()) != 0 {
		t.Error("lease left")
	}
}

func TestDecideSeesSampleAndLeases(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return Sample{MemPressure: 4}, nil }
	tk, _ := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1"})
	var saw Sample
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{}, func(sm Sample, _ []Lease) Decision { saw = sm; return Decision{OK: true} }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if saw.MemPressure != 4 {
		t.Errorf("sample not passed: %+v", saw)
	}
}

func TestConcurrentGoroutinesNeverOverAdmit(t *testing.T) {
	s := fastStore(t.TempDir())
	var mu sync.Mutex
	held, max := 0, 0
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := ctxT(t, 30*time.Second)
			tk, err := s.Ticket(ctx, lock.Holder{PID: os.Getpid(), RunID: fmt.Sprintf("r%d", i)})
			if err != nil {
				t.Error(err)
				return
			}
			h, err := s.Admit(ctx, tk, Pool{}, atMost(3), nil)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			held++
			if held > max {
				max = held
			}
			mu.Unlock()
			time.Sleep(15 * time.Millisecond)
			mu.Lock()
			held--
			mu.Unlock()
			h.Release()
		}(i)
	}
	wg.Wait()
	if max > 3 || max == 0 {
		t.Errorf("max concurrent = %d, want 1..3", max)
	}
}

func TestConcurrentProcessesNeverOverAdmit(t *testing.T) {
	dir := t.TempDir()
	var cmds []*bufio.Scanner
	for i := 0; i < 6; i++ {
		_, sc := spawn(t, dir, "run")
		cmds = append(cmds, sc)
	}
	for i, sc := range cmds {
		if l := line(t, sc); l != "admitted" {
			t.Fatalf("helper %d: %q", i, l)
		}
		if l := line(t, sc); !strings.HasPrefix(l, "ok") {
			t.Fatalf("helper %d: %q (more than 2 leases at once)", i, l)
		}
	}
}

func TestKilledHolderIsReclaimed(t *testing.T) {
	dir := t.TempDir()
	cmd, sc := spawn(t, dir, "hang")
	if l := line(t, sc); l != "admitted" {
		t.Fatal(l)
	}
	s := fastStore(dir)
	if n := len(s.Leases()); n != 1 {
		t.Fatalf("%d leases while the holder lives", n)
	}
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_, _ = cmd.Process.Wait()
	if n := len(s.Leases()); n != 0 {
		t.Errorf("killed holder's lease still counted: %d", n)
	}
}

func TestKilledHeadWaiterDoesNotBlockTheQueue(t *testing.T) {
	dir := t.TempDir()
	cmd, sc := spawn(t, dir, "ticket")
	if l := line(t, sc); l != "ticketed" {
		t.Fatal(l)
	}
	s := fastStore(dir)
	tk, err := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "mine"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		h, err := s.Admit(ctxT(t, 10*time.Second), tk, Pool{}, atMost(9), nil)
		if h != nil {
			h.Release() // its heartbeat must not write into the store after the test
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("admitted ahead of a live head ticket (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_, _ = cmd.Process.Wait()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestContainersKeepALeaseAlive(t *testing.T) {
	dir := t.TempDir()
	s := fastStore(dir)
	s.Alive = func(h lock.Holder) bool { return h.RunID == "r-containers" }
	h, err := s.Register(lock.Holder{PID: 1 << 30, RunID: "r-containers"}, InVM, Pool{CPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if n := len(s.Leases()); n != 1 {
		t.Errorf("a pid-less run with running containers must keep its lease: %d", n)
	}
	s.Alive = func(lock.Holder) bool { return false }
	if n := len(s.Leases()); n != 0 {
		t.Errorf("no pid, no containers: lease should be reaped: %d", n)
	}
}

func TestWaitingListsLiveTicketsInOrder(t *testing.T) {
	s := fastStore(t.TempDir())
	for i, r := range []string{"gamma", "delta"} {
		if _, err := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: fmt.Sprintf("r%d", i), Repo: r, Sha: "abc"}); err != nil {
			t.Fatal(err)
		}
	}
	w := s.Waiting()
	if len(w) != 2 || w[0].Repo != "gamma" || w[1].Repo != "delta" || w[0].Seq >= w[1].Seq || w[0].Sha != "abc" || w[0].Since.IsZero() {
		t.Fatalf("%+v", w)
	}
	if _, err := s.Ticket(context.Background(), lock.Holder{PID: gonePID(t), RunID: "r9", Repo: "epsilon"}); err != nil {
		t.Fatal(err)
	}
	if w := s.Waiting(); len(w) != 2 {
		t.Errorf("a dead waiter listed: %+v", w)
	}
	if es, _ := os.ReadDir(s.Dir + "/tickets"); len(es) != 3 {
		t.Error("Waiting must not remove anything")
	}
}

// gonePID is the pid of a process that has exited.
func gonePID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// A ticket is judged by its waiter's pid alone: a waiting job has no containers of its own, and its run's containers
// are covered by their leases. A killed waiter whose run's other container still runs frees its lane (design §4.8.1).
func TestDeadWaiterTicketFreesTheLane(t *testing.T) {
	dead := gonePID(t)
	s := fastStore(t.TempDir())
	s.Alive = func(h lock.Holder) bool { return h.PID == os.Getpid() || h.RunID == "killed" } // its run's container runs
	if _, err := s.TicketFor(context.Background(), lock.Holder{PID: dead, RunID: "killed", Repo: "alpha", Job: "e2e"}, InVM, Heavy, 1<<30); err != nil {
		t.Fatal(err)
	}
	if w := s.Waiting(); len(w) != 0 {
		t.Errorf("a dead waiter listed: %+v", w)
	}
	tk, err := s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "live", Repo: "beta", Job: "e2e"}, InVM, Heavy, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.AdmitAs(ctxT(t, 2*time.Second), tk, InVM, Pool{Mem: 1 << 30}, atMost(1), nil)
	if err != nil {
		t.Fatalf("the live waiter never got the empty heavy lane: %v", err)
	}
	h.Release()
}

// writeTicket writes a ticket file as another process's waiter would: pid, and Since as its ticket time.
func writeTicket(t *testing.T, s Store, seq int, repo string, pid int, since time.Time) string {
	t.Helper()
	if err := os.MkdirAll(s.ticketDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"Holder":{"PID":%d,"RunID":"%s","Repo":"%s","Since":"%s"}}`, pid, repo, repo, since.UTC().Format(time.RFC3339Nano))
	path := fmt.Sprintf("%s/%010d-%s", s.ticketDir(), seq, repo)
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// A ticket's process wrote it, so it started before the ticket's Since. A live pid whose process started after that
// is a reused number: the ticket holds no place (design §4.8.1). Against the real kernel.
func TestTicketOfAProcessStartedAfterItIsStale(t *testing.T) {
	if _, known := lock.StartedAfter(os.Getpid(), time.Now()); !known {
		t.Skip("process start times cannot be read here")
	}
	s := fastStore(t.TempDir())
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	reused := writeTicket(t, s, 1, "delta", cmd.Process.Pid, time.Now().Add(-time.Minute))
	writeTicket(t, s, 2, "gamma", cmd.Process.Pid, time.Now().Add(2*time.Second))
	if w := s.Waiting(); len(w) != 1 || w[0].Repo != "gamma" {
		t.Errorf("want only the ticket written after its process started: %+v", w)
	}
	if _, err := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r2", Repo: "zeta"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(reused); !os.IsNotExist(err) {
		t.Errorf("the reused pid's ticket was not reaped: %v", err)
	}
}

// A live waiter keeps its ticket however much wall time passes while it waits (a Mac asleep: its queue deadline is
// monotonic and has not passed). Where process start times cannot be read, the 6-hour rule bounds a ticket by time.
func TestLiveWaiterKeepsItsTicketAcrossAClockJump(t *testing.T) {
	s := fastStore(t.TempDir())
	queue, cancel := context.WithTimeout(context.Background(), 15*time.Minute) // the waiter's queue limit
	defer cancel()
	if _, err := s.TicketFor(queue, lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "gamma"}, InVM, Heavy, 1<<30); err != nil {
		t.Fatal(err)
	}
	ts := s.tickets()
	if len(ts) != 1 {
		t.Fatalf("%d tickets", len(ts))
	}
	for _, jump := range []time.Duration{12 * time.Minute, 70 * time.Minute, 5 * time.Hour, 7 * time.Hour, 30 * time.Hour} {
		if jump > 5*time.Hour {
			if _, known := lock.StartedAfter(os.Getpid(), time.Now()); !known {
				break // without start times the 6-hour rule bounds a ticket
			}
		}
		if why := ts[0].stale(time.Now().Add(jump)); why != "" {
			t.Errorf("after %s of wall time the live waiter's ticket is stale: %s", jump, why)
		}
	}
}

// A waiter never reaps its own ticket, even one that looks stale: its pass must not take its own place away.
func TestWaiterNeverReapsItsOwnTicket(t *testing.T) {
	if _, known := lock.StartedAfter(os.Getpid(), time.Now()); !known {
		t.Skip("process start times cannot be read here")
	}
	s := fastStore(t.TempDir())
	tk, err := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "gamma"})
	if err != nil {
		t.Fatal(err)
	}
	// A live waiter behind it: a ticket taken again would go behind this one.
	if _, err := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r2", Repo: "delta"}); err != nil {
		t.Fatal(err)
	}
	// Its Since before this process started reads as a reused pid to every other process.
	path := writeTicket(t, s, tk.Seq, "gamma", os.Getpid(), time.Now().Add(-24*time.Hour+time.Minute))
	if err := os.Rename(path, tk.path); err != nil {
		t.Fatal(err)
	}
	var seen []string
	place, seq := tk.path, tk.Seq
	_, err = s.AdmitAs(ctxT(t, 300*time.Millisecond), tk, InVM, Pool{Mem: 1 << 30}, atMost(0), func(why string) {
		if _, err := os.Stat(place); err != nil || tk.Seq != seq {
			seen = append(seen, "gone") // reaped, or queued again at the back
		}
		seen = append(seen, why)
	})
	if err == nil || len(seen) == 0 || seen[0] == "gone" {
		t.Errorf("err %v, notes %q: the waiter reaped its own ticket", err, seen)
	}
}

// A waiter whose ticket was removed from outside while it waits takes a new place at the back of its lane: it never
// starts without admission (design §4.8.3).
func TestWaiterWhoseTicketVanishedQueuesAgain(t *testing.T) {
	s := fastStore(t.TempDir())
	held, err := s.RegisterLane(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "delta"}, InVM, Light, 1<<30, 0)
	if err != nil {
		t.Fatal(err)
	}
	tk, err := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "gamma"})
	if err != nil {
		t.Fatal(err)
	}
	removed := make(chan struct{})
	type result struct {
		h   *Handle
		err error
	}
	done := make(chan result, 1)
	go func() {
		var once sync.Once
		h, err := s.AdmitAs(ctxT(t, 5*time.Second), tk, InVM, Pool{Mem: 1 << 30}, atMost(1), func(string) {
			once.Do(func() { _ = os.Remove(tk.path); close(removed) })
		})
		done <- result{h, err}
	}()
	<-removed
	time.Sleep(100 * time.Millisecond)
	select {
	case r := <-done:
		t.Fatalf("the waiter ended while the slot was held: lease %v err %v", r.h != nil, r.err)
	default:
	}
	if w := s.Waiting(); len(w) != 1 || w[0].Repo != "gamma" {
		t.Errorf("the waiter did not queue again: %+v", w)
	}
	held.Release()
	r := <-done
	if r.err != nil || r.h == nil {
		t.Fatalf("not admitted once the slot was free: %v", r.err)
	}
	r.h.Release()
}

func TestAdmitAsRecordsThePlace(t *testing.T) {
	s := fastStore(t.TempDir())
	tk, _ := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1"})
	h, err := s.AdmitAs(ctxT(t, 5*time.Second), tk, OnHost, Pool{CPU: 1}, atMost(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if ls := s.Leases(); len(ls) != 1 || ls[0].Place != OnHost {
		t.Errorf("%+v", ls)
	}
}

func TestQueuedMessageNamesWhoIsAheadAndThePosition(t *testing.T) {
	s := fastStore(t.TempDir())
	if _, err := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r0", Repo: "gamma", Sha: "3f1c2abdeadbeef"}); err != nil {
		t.Fatal(err)
	}
	tk, _ := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "delta"})
	var got string
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _ = s.Admit(ctx, tk, Pool{}, atMost(9), func(m string) { got = m })
	if !strings.HasPrefix(got, "queued behind gamma @ 3f1c2ab") || !strings.HasSuffix(got, ", position 2") || strings.Contains(got, "(0s)") {
		t.Errorf("%q", got)
	}
}

func TestAdmitLockOfACrashedAdmitterIsReclaimedEvenWithContainersUp(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Alive = func(h lock.Holder) bool { return h.RunID == "crashed" || h.RunID == "r1" } // the crashed run's containers still run
	if _, err := lock.Acquire(context.Background(), s.Dir, "admit", lock.Holder{PID: 1 << 30, RunID: "crashed"}, s.Alive, nil); err != nil {
		t.Fatal(err)
	}
	tk, err := s.Ticket(ctxT(t, 5*time.Second), lock.Holder{PID: os.Getpid(), RunID: "r1"})
	if err != nil {
		t.Fatalf("the admit lock guards scheduler files only; a dead process must not hold it: %v", err)
	}
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{CPU: 1}, atMost(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
}

func TestSampleFinishedAfterTheDeadlineDoesNotAdmit(t *testing.T) {
	s := fastStore(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	s.Sample = func(context.Context) (Sample, error) { cancel(); return Sample{}, nil }
	tk, err := s.Ticket(ctx, lock.Holder{PID: os.Getpid(), RunID: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	if h, err := s.Admit(ctx, tk, Pool{CPU: 1}, atMost(1), nil); err == nil {
		h.Release()
		t.Fatal("admitted after the queue deadline")
	}
	if n := len(s.Leases()); n != 0 {
		t.Errorf("%d leases", n)
	}
}

func TestLeaseCheckFinishedAfterTheDeadlineDoesNotAdmit(t *testing.T) {
	s := fastStore(t.TempDir())
	other, err := s.Register(lock.Holder{PID: os.Getpid(), RunID: "r0"}, OnHost, Pool{CPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	ctx, cancel := context.WithCancel(context.Background())
	tk, err := s.Ticket(ctx, lock.Holder{PID: os.Getpid(), RunID: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	s.Alive = func(h lock.Holder) bool {
		if h.RunID == "r0" {
			cancel() // the lease check runs past the deadline
		}
		return true
	}
	if h, err := s.Admit(ctx, tk, Pool{CPU: 1}, atMost(2), nil); err == nil {
		h.Release()
		t.Fatal("admitted after the queue deadline")
	}
	if n := len(s.Leases()); n != 1 {
		t.Errorf("%d leases, want only the first run's", n)
	}
}

// An admitted lease is a 0.4 lease: it writes a lane and a weight, and no ask or grant. A 0.4 reader counts it at its
// weight, as it counts a 0.3 lease at its grant.
func TestAdmittedLeaseWritesNoAskOrGrant(t *testing.T) {
	s := fastStore(t.TempDir())
	tk, _ := s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1"}, InVM, Light, 5)
	h, err := s.AdmitAs(ctxT(t, 5*time.Second), tk, InVM, Pool{Mem: 5}, atMost(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	es, _ := os.ReadDir(s.leaseDir())
	raw, _ := os.ReadFile(s.leaseDir() + "/" + es[0].Name())
	var rec struct{ Lease Lease }
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Lease.Ask != (Pool{}) || rec.Lease.Grant != (Pool{}) || rec.Lease.Weight != (Pool{CPU: 1, Mem: 5}) || rec.Lease.Lane != Light {
		t.Errorf("%s: %+v %v", raw, rec.Lease, err)
	}
	if l := s.Leases()[0]; l.Ask != (Pool{CPU: 1, Mem: 5}) || l.Grant != l.Ask {
		t.Errorf("read: %+v", l)
	}
}

// writeLease writes a lease file as an idem of another version wrote it.
func writeLease(t *testing.T, s Store, body string) {
	t.Helper()
	if err := os.MkdirAll(s.leaseDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.leaseDir()+"/old.json", []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOldLeaseFileReadsWeightAsAskAndGrant(t *testing.T) {
	s := fastStore(t.TempDir())
	now := time.Now().UTC().Format(time.RFC3339)
	writeLease(t, s, fmt.Sprintf(`{"Lease":{"ID":"old","Repo":"a","Weight":{"CPU":3,"Mem":1},"Admitted":"%s"},"Holder":{"PID":%d,"Since":"%s"},"Beat":"%s"}`,
		now, os.Getpid(), now, now))
	ls := s.Leases()
	if len(ls) != 1 || ls[0].Ask != (Pool{3, 1}) || ls[0].Grant != (Pool{3, 1}) {
		t.Fatalf("%+v", ls)
	}
}

func TestNewLeaseKeepsWeightForOlderReaders(t *testing.T) {
	s := fastStore(t.TempDir())
	tk, _ := s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1"}, InVM, Heavy, 4)
	decide := func(Sample, []Lease) Decision { return Decision{OK: true, Quota: 10.2, LegacyCPU: 10.2} }
	h, err := s.AdmitAs(ctxT(t, 5*time.Second), tk, InVM, Pool{Mem: 4}, decide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	es, _ := os.ReadDir(s.leaseDir())
	raw, _ := os.ReadFile(s.leaseDir() + "/" + es[0].Name())
	var old struct{ Lease struct{ Weight Pool } }
	if err := json.Unmarshal(raw, &old); err != nil || old.Lease.Weight != (Pool{CPU: 10.2, Mem: 4}) {
		t.Errorf("%s: %+v %v", raw, old, err)
	}
}

func TestQueuedNoteRepeatsOnlyWhenKindOrHoldersChange(t *testing.T) {
	s := fastStore(t.TempDir())
	hold, _ := s.Register(lock.Holder{PID: os.Getpid(), RunID: "r0"}, OnHost, Pool{CPU: 1})
	defer hold.Release()
	var mu sync.Mutex
	polls := 0
	kind := KindOtherMem
	decide := func(Sample, []Lease) Decision {
		mu.Lock()
		defer mu.Unlock()
		polls++
		return Decision{Kind: kind, Why: fmt.Sprintf("%d.0 GiB free", polls)} // the numbers change on every poll
	}
	tk, _ := s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1"}, InVM, Light, 0)
	var notes []string
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() { cancel(); <-done }() // the waiter writes its ticket until it returns: wait, before TempDir's cleanup
	go func() {
		defer close(done)
		_, _ = s.AdmitAs(ctx, tk, InVM, Pool{}, decide, func(m string) { mu.Lock(); notes = append(notes, m); mu.Unlock() })
	}()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return polls >= 6 })
	mu.Lock()
	n1 := len(notes)
	kind = KindMem
	p := polls
	mu.Unlock()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return polls >= p+4 })
	cancel()
	mu.Lock()
	defer mu.Unlock()
	if n1 != 1 || len(notes) != 2 {
		t.Errorf("notes %d then %d, want 1 then 2: %q", n1, len(notes), notes)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func TestWaitingCarriesAskAndWhy(t *testing.T) {
	s := fastStore(t.TempDir())
	hold, _ := s.Register(lock.Holder{PID: os.Getpid(), RunID: "r0"}, OnHost, Pool{CPU: 1})
	defer hold.Release()
	tk, _ := s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "delta", Job: "unit"}, InVM, Light, 4)
	decide := func(Sample, []Lease) Decision {
		return Decision{Kind: KindMem, Why: "host mem: 30.0 GiB in use + 4.0 GiB wanted is over the 85% ceiling (27.2 GiB)"}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() { cancel(); <-done }() // the waiter writes its ticket until it returns: wait, before TempDir's cleanup
	go func() { defer close(done); _, _ = s.AdmitAs(ctx, tk, InVM, Pool{Mem: 4}, decide, nil) }()
	waitFor(t, func() bool { w := s.Waiting(); return len(w) == 1 && w[0].Why != "" })
	w := s.Waiting()[0]
	if w.AskMem != 4 || w.Job != "unit" || w.Why != "host mem: 30.0 GiB in use + 4.0 GiB wanted is over the 85% ceiling (27.2 GiB)" {
		t.Errorf("%+v", w)
	}
}

func TestNonHeadWaiterSaysWhoIsAheadWithJobAndAge(t *testing.T) {
	s := fastStore(t.TempDir())
	_, _ = s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r0", Repo: "gamma", Job: "e2e", Sha: "3f1c2abdeadbeef"})
	tk, _ := s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "delta"})
	var got string
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	var inFile string
	_, _ = s.Admit(ctx, tk, Pool{}, atMost(9), func(m string) {
		got = m
		if w := s.Waiting(); len(w) == 2 {
			inFile = w[1].Why
		}
	})
	if !strings.HasPrefix(got, "queued behind gamma e2e @ 3f1c2ab") || !strings.HasSuffix(got, ", position 2") || strings.Contains(got, "(0s)") {
		t.Errorf("%q", got)
	}
	if inFile != got {
		t.Errorf("the ticket must carry the note: %q", inFile)
	}
}

func TestOlderTicketFileReadsWithZeroValues(t *testing.T) {
	s := fastStore(t.TempDir())
	if err := os.MkdirAll(s.ticketDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"Holder":{"PID":%d,"RunID":"r9","Repo":"gamma","Sha":"abc","Since":"%s"}}`, os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	if err := os.WriteFile(s.ticketDir()+"/0000000001-aaaa", []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	w := s.Waiting()
	if len(w) != 1 || w[0].Repo != "gamma" || w[0].Why != "" || w[0].AskMem != 0 || w[0].Lane != Light || w[0].Job != "" {
		t.Errorf("%+v", w)
	}
}

// A ticket written by 0.3 holds a CPU ask and a floor beside the memory ask. It still reads; the memory ask and the
// reason come through and the CPU figures are not carried on.
func TestTicketFrom03StillReads(t *testing.T) {
	s := fastStore(t.TempDir())
	if err := os.MkdirAll(s.ticketDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"Holder":{"PID":%d,"RunID":"r9","Repo":"gamma","Job":"e2e","Sha":"abc","Since":"%s"},"Ask":{"CPU":9,"Mem":4},"Floor":2.25,"Why":"host cpu: 1.4 cores free"}`,
		os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	if err := os.WriteFile(s.ticketDir()+"/0000000001-aaaa", []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	w := s.Waiting()
	if len(w) != 1 || w[0].Job != "e2e" || w[0].AskMem != 4 || w[0].Why != "host cpu: 1.4 cores free" || w[0].Lane != Light {
		t.Errorf("%+v", w)
	}
}

// Design §4.8.3: a young lease counts at its memory ask while the sample may not show its load. A measurement written
// while the machine is read must not stand for load the sample shows: decide sees each lease as measured before the
// sample began. Here lease a starts using its 20 GiB just after the sample read the machine; counted as measured, a
// 10 GiB ask would be admitted while a holds 20 GiB, over the Docker VM's 85% ceiling.
func TestMeasurementDuringTheSampleDoesNotHideAYoungLease(t *testing.T) {
	s := fastStore(t.TempDir())
	a, err := s.Register(lock.Holder{PID: os.Getpid(), RunID: "r0", Repo: "gamma"}, InVM, Pool{CPU: 7, Mem: 20 * gib})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	sm := Sample{HostCap: Pool{CPU: 12, Mem: 64 * gib}, VMCap: Pool{CPU: 12, Mem: 32 * gib}, Host: Pool{CPU: 1, Mem: 40 * gib}, VM: Pool{Mem: 12 * gib}}
	s.Sample = func(context.Context) (Sample, error) {
		a.SetMeasured(Pool{CPU: 7, Mem: 20 * gib})
		return sm, nil
	}
	tk, err := s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "delta"}, InVM, Light, 10*gib)
	if err != nil {
		t.Fatal(err)
	}
	var saw []Lease
	h, err := s.AdmitAs(ctxT(t, 5*time.Second), tk, InVM, Pool{Mem: 10 * gib}, func(_ Sample, l []Lease) Decision { saw = l; return Decision{OK: true} }, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if len(saw) != 1 || saw[0].Measured != (Pool{}) {
		t.Fatalf("decide saw %+v, want lease a as measured before the sample", saw)
	}
	if d := Admission(sm, saw, 10*gib, Light, InVM, 85, 1, time.Now()); d.OK {
		t.Errorf("admitted while a young lease's 20 GiB are not in the sample")
	}
}

// A waiter says where it runs, so a view can tell a container job from a native one.
func TestWaitingCarriesThePlace(t *testing.T) {
	s := fastStore(t.TempDir())
	_, _ = s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1"}, InVM, Light, gib)
	_, _ = s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r2"}, OnHost, Light, gib)
	w := s.Waiting()
	if len(w) != 2 || w[0].Place != InVM || w[1].Place != OnHost {
		t.Errorf("%+v", w)
	}
}

// A waiter says its lane and its memory ask, so `idem status` and `idem load` can show two queues.
func TestWaitingCarriesTheLane(t *testing.T) {
	s := fastStore(t.TempDir())
	_, _ = s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r1"}, InVM, Heavy, 6*gib)
	_, _ = s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r2"}, OnHost, Light, gib)
	_, _ = s.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "r3"})
	w := s.Waiting()
	if len(w) != 3 || w[0].Lane != Heavy || w[0].AskMem != 6*gib || w[1].Lane != Light || w[1].AskMem != gib || w[2].Lane != Light {
		t.Errorf("%+v", w)
	}
}

// Each lane is its own FIFO: a light ticket behind a waiting heavy ticket is its lane's head, and a heavy ticket
// behind another heavy ticket says it waits for the heavy lane.
func TestEachLaneHasItsOwnHead(t *testing.T) {
	s := fastStore(t.TempDir())
	ctx := context.Background()
	first, _ := s.TicketFor(ctx, lock.Holder{PID: os.Getpid(), RunID: "r0", Repo: "alpha", Job: "e2e", Sha: "3f1c2abdeadbeef"}, InVM, Heavy, gib)
	light, _ := s.TicketFor(ctx, lock.Holder{PID: os.Getpid(), RunID: "r1", Repo: "beta", Job: "unit"}, InVM, Light, gib)
	second, _ := s.TicketFor(ctx, lock.Holder{PID: os.Getpid(), RunID: "r2", Repo: "gamma", Job: "e2e"}, InVM, Heavy, gib)
	ok := func(Sample, []Lease) Decision { return Decision{OK: true} }

	h, w, err := s.try(ctx, second, InVM, Pool{Mem: gib}, ok)
	if err != nil || h != nil {
		t.Fatalf("the second heavy ticket was admitted ahead of the first (err %v)", err)
	}
	if !strings.HasPrefix(w.why, HeavyQueuedPrefix+"alpha e2e @ 3f1c2ab") || !strings.HasSuffix(w.why, ", position 2") || strings.Contains(w.why, "(0s)") {
		t.Errorf("%q", w.why)
	}
	if !strings.HasPrefix(w.key, KindQueued+"|") {
		t.Errorf("key %q", w.key)
	}
	h, w, err = s.try(ctx, light, InVM, Pool{Mem: gib}, ok)
	if err != nil || h == nil {
		t.Fatalf("the light head waited behind a heavy ticket: %q %v", w.why, err)
	}
	h.Release()
	_ = first
}

// forgetLastAdmit dates each lane's last admission to 1970, so the next poll is never held back by the spacing,
// whatever the clock does.
func forgetLastAdmit(t *testing.T, s Store) {
	t.Helper()
	for _, lane := range []Lane{Light, Heavy} {
		if err := os.Chtimes(s.laneAdmitPath(lane), time.Unix(0, 0), time.Unix(0, 0)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

// simJob is one job in the lane simulation.
type simJob struct {
	tk   *Ticket
	lane Lane
	mem  int64
	hold int // fake seconds it runs once admitted
	end  int
	h    *Handle
}

// P6 (design §4.8.3): a light job never waits for the heavy slot. Light and heavy tickets from three repos arrive at
// random over fake time; heavy jobs hold 5 to 60 s. Every waiting ticket is polled once per fake second, in random
// order, through the store's own pass under the admit lock. A light ticket must be admitted on the poll where it is
// its lane's head and its memory fits, and never otherwise; a heavy ticket on the poll where it is its lane's head,
// the slot is free and its memory fits. Heavy tickets so start in the order they were taken.
func TestLightNeverWaitsForHeavy(t *testing.T) {
	for seed := uint64(1); seed <= 3; seed++ {
		simulateLanes(t, seed)
	}
}

func simulateLanes(t *testing.T, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 6))
	s := fastStore(t.TempDir())
	s.Heartbeat = time.Hour
	hostCap, vmCap := Pool{CPU: 12, Mem: 32 << 30}, Pool{CPU: 12, Mem: 16 << 30}
	otherHost, otherVM := int64(8<<30), int64(2<<30)
	var running, waiting []*simJob
	// The machine as a sampler would read it: each job uses its whole memory ask from the start.
	s.Sample = func(context.Context) (Sample, error) {
		var used int64
		for _, j := range running {
			used += j.mem
		}
		sm := Sample{HostCap: hostCap, VMCap: vmCap, MemPressure: 2}
		sm.VM.Mem = otherVM + used
		sm.VMHost.Mem = sm.VM.Mem
		sm.Host.Mem = otherHost + sm.VMHost.Mem
		return sm, nil
	}
	fits := func(mem int64) bool {
		var used int64
		for _, j := range running {
			used += j.mem
		}
		return float64(otherVM+used+mem) <= 0.85*float64(vmCap.Mem) && float64(otherHost+otherVM+used+mem) <= 0.85*float64(hostCap.Mem)
	}
	headOf := func(lane Lane) *simJob {
		for _, j := range waiting {
			if j.lane == lane {
				return j
			}
		}
		return nil
	}
	heavyHeld := func() int {
		n := 0
		for _, j := range running {
			if j.lane == Heavy {
				n++
			}
		}
		return n
	}
	ctx := context.Background()
	repos := []string{"alpha", "beta", "gamma"}
	var heavyOrder []int
	lightPastHeavy := 0 // light admissions while a heavy ticket waited for the slot
	defer func() {
		for _, j := range append(running, waiting...) {
			if j.h != nil {
				j.h.Release()
			} else {
				j.tk.Cancel()
			}
		}
	}()
	for now := 0; now < 200; now++ {
		kept := running[:0]
		for _, j := range running {
			if j.end <= now {
				j.h.Release()
				continue
			}
			kept = append(kept, j)
		}
		running = kept
		for n := r.IntN(2); n > 0; n-- {
			j := &simJob{lane: Light, mem: int64(512+r.IntN(2560)) << 20, hold: 1 + r.IntN(10)}
			if r.IntN(7) == 0 {
				j.lane, j.mem, j.hold = Heavy, int64(2048+r.IntN(4096))<<20, 5+r.IntN(56)
			}
			repo := repos[r.IntN(len(repos))]
			tk, err := s.TicketFor(ctx, lock.Holder{PID: os.Getpid(), RunID: fmt.Sprintf("s%d-t%d-%d", seed, now, n), Repo: repo, Job: string(j.lane),
				Sha: "3f1c2abdeadbeef"}, InVM, j.lane, j.mem)
			if err != nil {
				t.Fatal(err)
			}
			j.tk = tk
			waiting = append(waiting, j)
		}
		poll := append([]*simJob(nil), waiting...)
		r.Shuffle(len(poll), func(a, b int) { poll[a], poll[b] = poll[b], poll[a] })
		for _, j := range poll {
			want := headOf(j.lane) == j && fits(j.mem) && (j.lane == Light || heavyHeld() < 1)
			heavyWaits := headOf(Heavy) != nil && heavyHeld() >= 1
			decide := func(sm Sample, ls []Lease) Decision {
				return Admission(sm, ls, j.mem, j.lane, InVM, 85, 1, time.Now())
			}
			h, w, err := s.try(ctx, j.tk, InVM, Pool{Mem: j.mem}, decide)
			if err != nil {
				t.Fatal(err)
			}
			if (h != nil) != want {
				t.Fatalf("seed %d, second %d: %s ticket %d (%d MiB): admitted %v, want %v (%s; %d running, %d heavy held)",
					seed, now, j.lane, j.tk.Seq, j.mem>>20, h != nil, want, w.why, len(running), heavyHeld())
			}
			if h == nil {
				continue
			}
			forgetLastAdmit(t, s) // spacing is not what this test is about
			h.SetMeasured(Pool{Mem: j.mem})
			j.h, j.end = h, now+j.hold
			running = append(running, j)
			for i, x := range waiting {
				if x == j {
					waiting = append(waiting[:i], waiting[i+1:]...)
					break
				}
			}
			if j.lane == Heavy {
				heavyOrder = append(heavyOrder, j.tk.Seq)
			} else if heavyWaits {
				lightPastHeavy++
			}
		}
	}
	for i := 1; i < len(heavyOrder); i++ {
		if heavyOrder[i] < heavyOrder[i-1] {
			t.Fatalf("seed %d: heavy tickets admitted out of order: %v", seed, heavyOrder)
		}
	}
	t.Logf("seed %d: %d heavy admissions, %d light admissions past a waiting heavy job, %d still waiting", seed, len(heavyOrder), lightPastHeavy, len(waiting))
	if len(heavyOrder) < 3 || lightPastHeavy < 10 {
		t.Errorf("seed %d: %d heavy admissions, %d light admissions past a waiting heavy job: the case was barely exercised",
			seed, len(heavyOrder), lightPastHeavy)
	}
}

// A lease whose idem process is gone while its containers still run is an orphan: it still counts (it holds memory,
// and maybe the heavy slot), and a waiter reaps its containers (design §4.8.3, "A holder that is gone"). A lease with
// neither is stale and is removed as before.
func TestOrphanedLeaseIsFound(t *testing.T) {
	s := fastStore(t.TempDir())
	gone := 1 << 30 // no such process
	s.Alive = func(h lock.Holder) bool { return h.RunID == "r-orphan" || pidAlive(h.PID) }
	orphan, err := s.Register(lock.Holder{PID: gone, RunID: "r-orphan", Repo: "gamma", Job: "e2e"}, InVM, Pool{Mem: gib})
	if err != nil {
		t.Fatal(err)
	}
	defer orphan.Release()
	live, _ := s.Register(lock.Holder{PID: os.Getpid(), RunID: "r-live", Repo: "beta"}, InVM, Pool{Mem: gib})
	defer live.Release()
	stale, _ := s.Register(lock.Holder{PID: gone, RunID: "r-stale", Repo: "delta"}, InVM, Pool{Mem: gib})
	defer stale.Release()

	orphans := s.Orphans()
	if len(orphans) != 1 || orphans[0].Holder.RunID != "r-orphan" || orphans[0].Lease.Repo != "gamma" || orphans[0].Lease.ID != orphan.Lease().ID {
		t.Fatalf("orphans = %+v", orphans)
	}
	ls := s.Leases()
	if len(ls) != 2 {
		t.Errorf("leases = %+v, want the orphan and the live one; the stale one removed", ls)
	}
	if again := s.Orphans(); len(again) != 1 {
		t.Errorf("Orphans must not remove the orphan: %+v", again)
	}
}

// admitBy decides as enforce will: memory and the heavy lane, width 1, ceiling 85.
func admitBy(mem int64, lane Lane, place Place) func(Sample, []Lease) Decision {
	return func(sm Sample, ls []Lease) Decision { return Admission(sm, ls, mem, lane, place, 85, 1, time.Now()) }
}

// admitNow admits tk in one pass of the store, or fails the test, and dates the admission back so the spacing holds
// nothing up after it.
func admitNow(t *testing.T, s Store, tk *Ticket, mem int64, lane Lane) *Handle {
	t.Helper()
	h, w, err := s.try(context.Background(), tk, InVM, Pool{Mem: mem}, admitBy(mem, lane, InVM))
	if err != nil || h == nil {
		t.Fatalf("not admitted: %q %v", w.why, err)
	}
	forgetLastAdmit(t, s)
	t.Cleanup(h.Release)
	return h
}

// pollOnce is one pass of the store for tk that must not admit it.
func pollOnce(t *testing.T, s Store, tk *Ticket, mem int64, lane Lane) waiting {
	t.Helper()
	h, w, err := s.try(context.Background(), tk, InVM, Pool{Mem: mem}, admitBy(mem, lane, InVM))
	if err != nil {
		t.Fatal(err)
	}
	if h != nil {
		h.Release()
		t.Fatalf("%s ticket %d admitted", lane, tk.Seq)
	}
	return w
}

func holder(run, repo, job string) lock.Holder {
	return lock.Holder{PID: os.Getpid(), RunID: run, Repo: repo, Job: job, Sha: "3f1c2abdeadbeef"}
}

// Design §4.8.5: a waiter's note repeats only when its kind or the holders change. A heavy job waiting for the slot
// waits on the heavy leases only: a light job starting or ending changes nothing it waits for.
func TestLaneNoteIgnoresLightLeases(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	ctx := context.Background()
	first, _ := s.TicketFor(ctx, holder("r0", "alpha", "e2e"), InVM, Heavy, gib)
	admitNow(t, s, first, gib, Heavy)
	waiter, _ := s.TicketFor(ctx, holder("r1", "beta", "e2e"), InVM, Heavy, gib)
	before := pollOnce(t, s, waiter, gib, Heavy)
	if !strings.HasPrefix(before.key, KindLane+"|") {
		t.Fatalf("key %q (%s), want a lane wait", before.key, before.why)
	}
	light, err := s.Register(holder("r2", "gamma", "unit"), InVM, Pool{Mem: gib})
	if err != nil {
		t.Fatal(err)
	}
	during := pollOnce(t, s, waiter, gib, Heavy)
	light.Release()
	after := pollOnce(t, s, waiter, gib, Heavy)
	if during.key != before.key || after.key != before.key {
		t.Errorf("keys %q, %q, %q: a light lease changed the heavy waiter's holders", before.key, during.key, after.key)
	}
}

// What a waiter in the other lane prints while an oversized head waits to run alone.
const drainWhy = "waiting for alpha e2e @ 3f1c2ab to run alone: its memory ask is over the ceiling"

// Design §4.8.3 point 3: a job whose memory ask alone is over the ceiling is admitted only when no other lease is
// held. With a head per lane, the other lane would keep starting jobs and that moment might never come. So while
// either lane's head waits as oversized, the other lane starts nothing new; it clears once the oversized job has run.
func TestOversizedHeadHoldsBackTheOtherLane(t *testing.T) {
	for _, tc := range []struct {
		name     string
		big, few Lane
	}{
		{"heavy head, light job", Heavy, Light},
		{"light head, heavy job", Light, Heavy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fastStore(t.TempDir())
			s.Sample = func(context.Context) (Sample, error) { return base(), nil }
			ctx := context.Background()
			hold, err := s.Register(holder("r0", "gamma", "lint"), OnHost, Pool{Mem: gib})
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Release()
			big, _ := s.TicketFor(ctx, holder("r1", "alpha", "e2e"), InVM, tc.big, 16*gib)
			small, _ := s.TicketFor(ctx, holder("r2", "beta", "unit"), InVM, tc.few, gib)

			if w := pollOnce(t, s, big, 16*gib, tc.big); !strings.HasPrefix(w.key, KindOversized+"|") {
				t.Fatalf("big: %q (%s), want an oversized wait", w.key, w.why)
			}
			w := pollOnce(t, s, small, gib, tc.few)
			if w.why != drainWhy || w.key != KindDrain+"|"+big.ID {
				t.Errorf("small: %q (%q), want %q", w.why, w.key, drainWhy)
			}
			if ws := s.Waiting(); len(ws) != 2 || ws[1].Why != drainWhy {
				t.Errorf("idem status must see the same note: %+v", ws)
			}
			// A 0.3 idem reads the oversized ticket as it reads any: the kind is a field it does not know.
			raw, err := os.ReadFile(big.path)
			if err != nil {
				t.Fatal(err)
			}
			var old struct {
				Holder lock.Holder
				Place  Place
				Ask    Pool
				Floor  float64
				Why    string
			}
			if err := json.Unmarshal(raw, &old); err != nil || old.Holder.Repo != "alpha" || !strings.Contains(old.Why, "16.0 GiB wanted") ||
				!strings.Contains(string(raw), `"Kind":"oversized"`) {
				t.Errorf("ticket %s: %+v %v", raw, old, err)
			}

			hold.Release() // the machine empties: the oversized job runs alone
			hb := admitNow(t, s, big, 16*gib, tc.big)
			if w := pollOnce(t, s, small, gib, tc.few); !strings.HasPrefix(w.key, KindMem+"|") {
				t.Errorf("small beside the oversized job: %q (%s), want a memory wait", w.key, w.why)
			}
			hb.Release()
			admitNow(t, s, small, gib, tc.few)
		})
	}
}

// An oversized head held back only by the spacing keeps its mark. Otherwise, when the machine empties within the
// spacing of the last admission, the other lane slips a job in, the machine is not empty again, and with short
// jobs that repeats: the oversized job could wait for ever.
func TestOversizedHeadKeepsItsMarkWhileSpaced(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	s.Spacing = time.Hour
	ctx := context.Background()
	hold, err := s.Register(holder("r0", "gamma", "lint"), OnHost, Pool{Mem: gib})
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()
	big, _ := s.TicketFor(ctx, holder("r1", "alpha", "e2e"), InVM, Heavy, 16*gib)
	small, _ := s.TicketFor(ctx, holder("r2", "beta", "unit"), InVM, Light, gib)
	if w := pollOnce(t, s, big, 16*gib, Heavy); !strings.HasPrefix(w.key, KindOversized+"|") {
		t.Fatalf("big: %q (%s), want an oversized wait", w.key, w.why)
	}
	hold.Release() // the machine empties a moment after the last heavy admission
	if err := writeAtomic(s.laneAdmitPath(Heavy), []byte("r0")); err != nil {
		t.Fatal(err)
	}
	if w := pollOnce(t, s, big, 16*gib, Heavy); w.key != "spacing" {
		t.Fatalf("big: %q (%s), want the spacing wait", w.key, w.why)
	}
	if w := pollOnce(t, s, small, gib, Light); w.why != drainWhy {
		t.Errorf("small slipped past the oversized head while it waited on the spacing: %q", w.why)
	}
	forgetLastAdmit(t, s)
	admitNow(t, s, big, 16*gib, Heavy)
}

// An oversized head whose waiter is gone holds back nothing: its ticket is reaped like any other.
func TestDeadOversizedHeadHoldsNothingBack(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	if err := os.MkdirAll(s.ticketDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	ticket := func(pid int) {
		raw := fmt.Sprintf(`{"Holder":{"pid":%d,"run":"r0","repo":"alpha","sha":"3f1c2abdeadbeef","job":"e2e","since":"%s"},"Lane":"heavy","Ask":{"CPU":0,"Mem":%d},"Kind":"oversized"}`,
			pid, time.Now().UTC().Format(time.RFC3339), 16*gib)
		if err := os.WriteFile(s.ticketDir()+"/0000000001-aaaa", []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ticket(os.Getpid())
	small, _ := s.TicketFor(context.Background(), holder("r1", "beta", "unit"), InVM, Light, gib)
	if w := pollOnce(t, s, small, gib, Light); w.why != drainWhy {
		t.Fatalf("live oversized head: %q", w.why)
	}
	ticket(1 << 30) // its waiter is gone
	admitNow(t, s, small, gib, Light)
}

// Design §4.8.3, "A holder that is gone": a heavy lease whose idem was killed while its container runs holds the heavy
// slot. A waiter reaps the container by the holder's run once, reads the leases again, and is admitted.
func TestWaiterReapsAGoneHolder(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	gone := 1 << 30 // no such process
	running := true // the gone holder's container; only the waiter's own goroutine reads or changes it
	s.Alive = func(h lock.Holder) bool { return pidAlive(h.PID) || (h.RunID == "r-gone" && running) }
	var reaped []string
	s.Reap = func(_ context.Context, o Orphan) {
		reaped = append(reaped, o.Holder.RunID)
		running = false
	}
	held, err := s.RegisterLane(lock.Holder{PID: gone, RunID: "r-gone", Repo: "gamma", Job: "e2e", Sha: "3f1c2abdeadbeef"}, InVM, Heavy, gib, 10.2)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if ls := s.Leases(); len(ls) != 1 || ls[0].Lane != Heavy {
		t.Fatalf("fixture: leases %+v, want the gone holder's heavy lease", ls)
	}
	tk, err := s.TicketFor(context.Background(), holder("r1", "beta", "e2e"), InVM, Heavy, gib)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.AdmitAs(ctxT(t, 5*time.Second), tk, InVM, Pool{Mem: gib}, admitBy(gib, Heavy, InVM), nil)
	if err != nil {
		t.Fatalf("the gone holder kept the heavy slot: %v (reaped %v)", err, reaped)
	}
	defer h.Release()
	if len(reaped) != 1 || reaped[0] != "r-gone" {
		t.Errorf("reaped %v, want the gone holder's run once", reaped)
	}
	if ls := s.Leases(); len(ls) != 1 || ls[0].ID != h.Lease().ID {
		t.Errorf("leases %+v, want only the waiter's", ls)
	}
}

// A live holder, and one that is plainly gone, are never reaped: only a lease whose pid is gone while its containers
// run is.
func TestWaiterReapsOnlyOrphans(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	s.Alive = func(h lock.Holder) bool { return pidAlive(h.PID) }
	s.Reap = func(_ context.Context, o Orphan) { t.Errorf("reaped %+v", o) }
	live, _ := s.RegisterLane(holder("r-live", "gamma", "unit"), InVM, Light, gib, 0)
	defer live.Release()
	stale, _ := s.RegisterLane(lock.Holder{PID: 1 << 30, RunID: "r-stale"}, InVM, Light, gib, 0)
	defer stale.Release()
	tk, _ := s.TicketFor(context.Background(), holder("r1", "beta", "lint"), InVM, Light, gib)
	admitNow(t, s, tk, gib, Light)
}

// sleepGroup starts `sleep 30` in a process group of its own, as `idem lock` starts its command, and returns the
// group and a channel that closes once the process has exited and been waited for.
func sleepGroup(t *testing.T) (int, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-exited })
	return cmd.Process.Pid, exited
}

// Design §4.8.7: a heavy `idem lock` lease whose idem process is gone is stale whatever its process group does, and
// the next waiter stops that group under the admit lock and takes the slot. A plain read lists the lease and stops
// nothing; a light lock lease keeps the plain rule (alive while its group lives).
func TestHeavyLockHolderGoneIsStale(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	// The holder rule `idem lock` uses: its pid, or a member of its command's process group.
	s.Alive = func(h lock.Holder) bool { return pidAlive(h.PID) || (h.PGID > 0 && groupAlive(h.PGID)) }
	gone := 1 << 30
	lightGroup, _ := sleepGroup(t)
	light, err := s.RegisterLane(lock.Holder{PID: gone, RunID: "r-light", Repo: "gamma", Job: "seed"}, OnHost, Light, gib, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer light.Release()
	light.SetPGID(lightGroup)
	heavyGroup, exited := sleepGroup(t)
	heavy, err := s.RegisterLane(lock.Holder{PID: gone, RunID: "r-heavy", Repo: "gamma", Job: "e2e"}, OnHost, Heavy, gib, 10.2)
	if err != nil {
		t.Fatal(err)
	}
	defer heavy.Release()
	heavy.SetPGID(heavyGroup)

	if ls := s.Leases(); len(ls) != 2 {
		t.Fatalf("a plain read: leases %+v, want both (it stops nothing)", ls)
	}
	if !groupAlive(heavyGroup) {
		t.Fatal("a plain read stopped the group")
	}
	tk, _ := s.TicketFor(context.Background(), holder("r2", "beta", "e2e"), OnHost, Heavy, gib)
	h, err := s.AdmitAs(ctxT(t, 20*time.Second), tk, OnHost, Pool{Mem: gib}, admitBy(gib, Heavy, OnHost), nil)
	if err != nil {
		t.Fatalf("the gone heavy lock holder kept the slot: %v", err)
	}
	defer h.Release()
	select {
	case <-exited:
	case <-time.After(5 * time.Second): // a guard only: the group was stopped before AdmitAs returned
		t.Fatal("the gone heavy holder's process group still runs")
	}
	ls := s.Leases()
	if len(ls) != 2 || !groupAlive(lightGroup) {
		t.Errorf("leases %+v, light group alive %v: want the waiter's and the light lock's, whose group runs on", ls, groupAlive(lightGroup))
	}
	for _, l := range ls {
		if l.Job == "e2e" && l.Repo == "gamma" {
			t.Errorf("the gone heavy holder's lease is still there: %+v", l)
		}
	}
}

// writeGoneLease writes a lease file as an idem that is no longer there left it: no heartbeat rewrites it.
func writeGoneLease(t *testing.T, s Store, id string, lane Lane, who lock.Holder) {
	t.Helper()
	if err := os.MkdirAll(s.leaseDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(record{
		Lease:  Lease{ID: id, Repo: who.Repo, Job: who.Job, Place: OnHost, Lane: lane, Weight: Pool{CPU: 10.2, Mem: gib}, Admitted: who.Since},
		Holder: who,
		Beat:   time.Now(),
	})
	if err := os.WriteFile(filepath.Join(s.leaseDir(), id+".json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// heavyWaiter takes the heavy slot within 5 s, or fails the test.
func heavyWaiter(t *testing.T, s Store) {
	t.Helper()
	tk, err := s.TicketFor(context.Background(), holder("r2", "beta", "e2e"), OnHost, Heavy, gib)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.AdmitAs(ctxT(t, 5*time.Second), tk, OnHost, Pool{Mem: gib}, admitBy(gib, Heavy, OnHost), nil)
	if err != nil {
		t.Fatalf("the heavy slot was not freed: %v", err)
	}
	h.Release()
}

// lockAlive is the holder rule `idem lock` uses: its pid, or a member of its command's process group.
func lockAlive(h lock.Holder) bool { return pidAlive(h.PID) || (h.PGID > 0 && groupAlive(h.PGID)) }

// A heavy lock lease whose idem LIVES but is older than lock.PIDReuse (6 h) is stale, since its pid was
// probably reused; it is dropped, and the group is never stopped: a live pid may own it.
func TestOldHeavyLockLeaseWithALivePidIsDroppedNotStopped(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	s.Alive = lockAlive
	group, _ := sleepGroup(t)
	old := time.Now().Add(-7 * time.Hour)
	writeGoneLease(t, s, "old", Heavy, lock.Holder{PID: os.Getpid(), PGID: group, PGIDAt: old, RunID: "r-old", Repo: "gamma", Job: "soak", Since: old})
	heavyWaiter(t, s)
	if !groupAlive(group) {
		t.Error("the group of a holder whose pid lives was stopped")
	}
	if ls := s.Leases(); len(ls) != 0 {
		t.Errorf("leases %+v: the old lease is still there", ls)
	}
}

// A gone heavy lock holder whose group number now belongs to an unrelated group (its leader started after
// the holder recorded it) frees the slot, and that group survives.
func TestGoneHeavyLockLeaseLeavesAReusedGroupAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	s.Alive = lockAlive
	recorded := time.Now().Add(-time.Minute)
	unrelated, _ := sleepGroup(t)
	writeGoneLease(t, s, "gone", Heavy, lock.Holder{PID: 1 << 30, PGID: unrelated, PGIDAt: recorded, RunID: "r-gone", Repo: "gamma", Job: "e2e", Since: recorded})
	heavyWaiter(t, s)
	if !groupAlive(unrelated) {
		t.Error("an unrelated group was stopped")
	}
}

// A gone heavy lock holder whose group only another user's processes are in (EPERM) is not idem's to stop
// and cannot be stopped: the lease is dropped and the slot frees, instead of the slot being held forever.
func TestGoneHeavyLockLeaseWithAnotherUsersGroupFreesTheSlot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: every group can be signaled")
	}
	out, err := exec.Command("ps", "-axo", "pid=,pgid=,uid=").Output()
	if err != nil {
		t.Skipf("ps: %v", err)
	}
	root := 0
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == f[1] && f[2] == "0" && f[0] != "1" {
			pg, _ := strconv.Atoi(f[0])
			if err := syscall.Kill(-pg, 0); errors.Is(err, syscall.EPERM) {
				root = pg
				break
			}
		}
	}
	if root == 0 {
		t.Skip("no root-owned process group")
	}
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	s.Alive = lockAlive
	writeGoneLease(t, s, "gone", Heavy, lock.Holder{PID: 1 << 30, PGID: root, PGIDAt: time.Now(), RunID: "r-gone", Repo: "gamma", Job: "e2e", Since: time.Now()})
	heavyWaiter(t, s)
}

// orphanStore is a store holding a heavy lease whose idem is gone while its container runs until running is cleared.
func orphanStore(t *testing.T, running *atomic.Bool) Store {
	t.Helper()
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) { return base(), nil }
	running.Store(true)
	s.Alive = func(h lock.Holder) bool { return pidAlive(h.PID) || (h.RunID == "r-gone" && running.Load()) }
	writeGoneLease(t, s, "gone", Heavy, lock.Holder{PID: 1 << 30, RunID: "r-gone", Repo: "gamma", Job: "e2e", Since: time.Now()})
	return s
}

// A reap runs without the admit lock: while one waiter's reap is slow, the lock is free for every other waiter.
// The orphan's lease still counts until it is gone, so admission stays right.
func TestReapRunsWithoutTheAdmitLock(t *testing.T) {
	var running atomic.Bool
	s := orphanStore(t, &running)
	entered, release := make(chan struct{}), make(chan struct{})
	s.Reap = func(context.Context, Orphan) {
		close(entered)
		<-release
		running.Store(false)
	}
	done := make(chan error, 1)
	go func() {
		tk, err := s.TicketFor(context.Background(), holder("r1", "beta", "e2e"), OnHost, Heavy, gib)
		if err == nil {
			var h *Handle
			if h, err = s.AdmitAs(ctxT(t, 10*time.Second), tk, OnHost, Pool{Mem: gib}, admitBy(gib, Heavy, OnHost), nil); err == nil {
				h.Release()
			}
		}
		done <- err
	}()
	<-entered
	rel, err := s.lock(ctxT(t, 2*time.Second), holder("r3", "delta", "lint"), nil)
	close(release)
	if err != nil {
		<-done
		t.Fatalf("the admit lock was held during the reap: %v", err)
	}
	rel()
	if err := <-done; err != nil {
		t.Fatalf("the waiter was not admitted after the reap: %v", err)
	}
}

// A reap that leaves the orphan in place is not tried again at once: a waiter tries each lease once a minute.
func TestAFailedReapIsNotRetriedAtOnce(t *testing.T) {
	var running atomic.Bool
	s := orphanStore(t, &running)
	var reaps atomic.Int32
	s.Reap = func(context.Context, Orphan) { reaps.Add(1) }
	tk, err := s.TicketFor(context.Background(), holder("r1", "beta", "e2e"), OnHost, Heavy, gib)
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	_, err = s.AdmitAs(ctxT(t, 500*time.Millisecond), tk, OnHost, Pool{Mem: gib}, admitBy(gib, Heavy, OnHost), func(w string) { notes = append(notes, w) })
	if err == nil {
		t.Fatal("admitted beside an orphan holding the heavy slot")
	}
	if n := reaps.Load(); n != 1 {
		t.Errorf("reaped %d times in 0.5 s, want once", n)
	}
	if len(notes) == 0 || !strings.HasPrefix(notes[0], HeavyQueuedPrefix) {
		t.Errorf("notes %q: the waiter still says what it waits for", notes)
	}
}

// A waiter whose context has ended stops no more groups: a stop then would be an immediate SIGKILL,
// with no grace.
func TestClearStopsNothingOnceTheContextEnded(t *testing.T) {
	if testing.Short() {
		t.Skip("starts process groups")
	}
	s := fastStore(t.TempDir())
	group, exited := sleepGroup(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := cleanup{groups: []Orphan{{Lease: Lease{ID: "gone"}, Holder: lock.Holder{PID: 1 << 30, PGID: group, PGIDAt: time.Now()}}}}
	s.clear(ctx, c, &Ticket{tried: map[string]time.Time{}})
	// A signal is delivered asynchronously: a group that was signaled exits within moments; one that was not, never.
	select {
	case <-exited:
		t.Error("a group was stopped after the context ended")
	case <-time.After(time.Second):
	}
}

// SetPGID writes the group to the lease file at once: the lease is written before the command starts (design §4.8.7).
func TestSetPGIDRewritesTheLease(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Heartbeat = time.Hour
	h, err := s.RegisterLane(holder("r1", "gamma", "e2e"), OnHost, Heavy, gib, 10.2)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	h.SetPGID(4242)
	raw, err := os.ReadFile(h.path)
	if err != nil {
		t.Fatal(err)
	}
	var rec record
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Holder.PGID != 4242 || rec.Lease.Lane != Heavy || rec.Lease.Weight != (Pool{CPU: 10.2, Mem: gib}) || rec.Lease.Ask != (Pool{}) || rec.Lease.Grant != (Pool{}) {
		t.Errorf("lease file %+v", rec)
	}
}

// RegisterLane writes a 0.4 lease: its lane, Ask and Grant zero, and the weight an older idem reads (design §4.8.1).
func TestRegisterLaneWritesA04Lease(t *testing.T) {
	s := fastStore(t.TempDir())
	for _, tc := range []struct {
		lane Lane
		cap  float64
		want Pool
	}{{Heavy, 10.2, Pool{CPU: 10.2, Mem: gib}}, {Light, 0, Pool{CPU: 1, Mem: gib}}, {Heavy, 0, Pool{CPU: 1, Mem: gib}}} {
		h, err := s.RegisterLane(holder("r1", "gamma", "e2e"), InVM, tc.lane, gib, tc.cap)
		if err != nil {
			t.Fatal(err)
		}
		l := h.Lease()
		h.Release()
		if l.Lane != tc.lane || l.Weight != tc.want || l.Ask != (Pool{}) || l.Grant != (Pool{}) || l.Quota != 0 {
			t.Errorf("%s cap %v: %+v", tc.lane, tc.cap, l)
		}
	}
}

// A live hub run's heavy `idem lock` style lease (a recorded group) older than 6 hours is still held when its pid's
// process started before it was taken; only a reused pid is dropped (design §4.8.1).
func TestOldHeavyLeaseOfALivePidThatStartedBeforeItIsKept(t *testing.T) {
	if _, known := lock.StartedAfter(os.Getpid(), time.Now()); !known {
		t.Skip("process start times cannot be read here")
	}
	s := fastStore(t.TempDir())
	s.Alive = lockAlive
	taken := time.Now().Add(time.Minute) // a lease from just after this process started
	writeGoneLease(t, s, "held", Heavy, lock.Holder{PID: os.Getpid(), PGID: 1 << 30, PGIDAt: taken, RunID: "r-hub", Repo: "alpha", Job: "e2e", Since: taken})
	later := taken.Add(lock.PIDReuse + time.Hour)
	fs := s.leaseFiles()
	if len(fs) != 1 {
		t.Fatalf("%d lease files", len(fs))
	}
	if got := s.judge(fs[0], later); got != leaseLive {
		t.Errorf("a live holder that started before its lease, 7h on: state %v, want live", got)
	}
	// A plain lease (no group) of the same holder.
	writeGoneLease(t, s, "plain", Light, lock.Holder{PID: os.Getpid(), RunID: "r-hub", Repo: "alpha", Job: "unit", Since: taken})
	for _, f := range s.leaseFiles() {
		if got := s.judge(f, later); got != leaseLive {
			t.Errorf("%s: state %v, want live", f.rec.Lease.ID, got)
		}
	}
}

// Without a readable start time nothing says the pid is the same process, so the 6-hour rule applies; with one that
// is after the lease, the pid was reused and the lease is dropped.
func TestOldLeaseOfAReusedPidIsStale(t *testing.T) {
	if _, known := lock.StartedAfter(os.Getpid(), time.Now()); !known {
		t.Skip("process start times cannot be read here")
	}
	s := fastStore(t.TempDir())
	s.Alive = lockAlive
	old := time.Now().Add(-7 * time.Hour) // this process started after it
	writeGoneLease(t, s, "plain", Light, lock.Holder{PID: os.Getpid(), RunID: "r-old", Repo: "alpha", Job: "unit", Since: old})
	for _, f := range s.leaseFiles() {
		if got := s.judge(f, time.Now()); got != leaseStale {
			t.Errorf("state %v, want stale", got)
		}
	}
}
