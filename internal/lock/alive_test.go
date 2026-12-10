package lock

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestPIDAliveOfLiveAndMissingProcesses(t *testing.T) {
	if !PIDAlive(os.Getpid()) {
		t.Error("this process is not alive")
	}
	for _, pid := range []int{0, -1, 1 << 30} {
		if PIDAlive(pid) {
			t.Errorf("pid %d is alive", pid)
		}
	}
}

// A process that exited and was never waited for is a zombie: it holds nothing, and a lock or lease that names it must
// not stay held until the parent gets round to it (or forever, when the parent is stuck).
func TestAZombieIsNotAlive(t *testing.T) {
	if !zombieKnown {
		t.Skip("process states cannot be read here")
	}
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for PIDAlive(cmd.Process.Pid) {
		if time.Now().After(deadline) {
			t.Fatal("an exited, unreaped child still counts as alive")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !isZombie(cmd.Process.Pid) {
		t.Error("the exited child is not read as a zombie")
	}
	_ = cmd.Wait()
	if PIDAlive(cmd.Process.Pid) {
		t.Error("a reaped child is alive")
	}
}

// A running child that has not exited is alive, and is not a zombie.
func TestARunningChildIsAliveAndNotAZombie(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if !PIDAlive(cmd.Process.Pid) || isZombie(cmd.Process.Pid) {
		t.Error("a running child is not alive")
	}
}

// A zombie holder's lock is stale: the stale-lock rule asks the pid check, which says it is gone.
func TestAZombieHolderIsStale(t *testing.T) {
	if !zombieKnown {
		t.Skip("process states cannot be read here")
	}
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for PIDAlive(cmd.Process.Pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	h := &Holder{PID: cmd.Process.Pid, Since: time.Now()}
	alive := func(h Holder) bool { return PIDAlive(h.PID) }
	if why := StaleReason(h, time.Now().Add(7*time.Hour), alive, time.Hour); why == "" {
		t.Error("a zombie holder's lock is not stale")
	}
}
