package sched

import (
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/lock"
)

// A waiter that exited and was never collected by its parent (a zombie) holds no place in the queue: kill(pid, 0) still
// answers for it, but nothing is there to wait.
func TestAZombiesTicketHoldsNoPlace(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for lock.PIDAlive(cmd.Process.Pid) {
		if time.Now().After(deadline) {
			if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
				t.Skip("process states cannot be read here")
			}
			t.Fatal("an exited, unreaped child still counts as alive: a zombie holds a place")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s := fastStore(t.TempDir())
	writeTicket(t, s, 1, "alpha", cmd.Process.Pid, time.Now())
	if w := s.Waiting(); len(w) != 0 {
		t.Errorf("a zombie's ticket still waits: %+v", w)
	}
}
