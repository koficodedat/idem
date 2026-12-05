package sched

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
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
		Spacing:   time.Millisecond,
		Heartbeat: 20 * time.Millisecond,
		PollMin:   5 * time.Millisecond,
		PollMax:   20 * time.Millisecond,
		Sample:    func(context.Context) (Sample, error) { return Sample{}, nil },
	}
}

// atMost admits while fewer than n leases are held.
func atMost(n int) func(Sample, []Lease) (bool, string) {
	return func(_ Sample, l []Lease) (bool, string) {
		if len(l) >= n {
			return false, fmt.Sprintf("%d leases held", len(l))
		}
		return true, ""
	}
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
		select {}
	}
	h, err := s.Admit(ctx, tk, Pool{CPU: 1, Mem: 1}, atMost(2), nil)
	if err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	fmt.Println("admitted")
	if mode == "hang" {
		select {}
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
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{CPU: 2, Mem: 3}, atMost(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	ls := s.Leases()
	if len(ls) != 1 || ls[0].Weight != (Pool{CPU: 2, Mem: 3}) || ls[0].Repo != "a" || ls[0].ID == "" {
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
		_, err := s.Admit(ctxT(t, 5*time.Second), second, Pool{}, atMost(1), func(m string) { mu.Lock(); notes = append(notes, m); mu.Unlock() })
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
	_, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{}, func(sm Sample, _ []Lease) (bool, string) { saw = sm; return true, "" }, nil)
	if err != nil {
		t.Fatal(err)
	}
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
		_, err := s.Admit(ctxT(t, 10*time.Second), tk, Pool{}, atMost(9), nil)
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
	s.Alive = func(lock.Holder) bool { return false }
	if len(s.Waiting()) != 0 {
		t.Error("dead waiters listed")
	}
	if es, _ := os.ReadDir(s.Dir + "/tickets"); len(es) != 2 {
		t.Error("Waiting must not remove anything")
	}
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
	if got != "queued behind gamma @ 3f1c2ab, position 2" {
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
