package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

// idemRun runs the real binary in the test repo with the given user config and returns its exit code and output.
func (e *env) idemRun(userConfig string, args ...string) (int, string) {
	e.t.Helper()
	cfgDir := filepath.Join(filepath.Dir(e.work), "config")
	_ = os.MkdirAll(filepath.Join(cfgDir, "idem"), 0o755)
	if err := os.WriteFile(filepath.Join(cfgDir, "idem", "config.yml"), []byte(userConfig), 0o644); err != nil {
		e.t.Fatal(err)
	}
	cmd := exec.Command(idemBin, append([]string{"run"}, args...)...)
	cmd.Dir, cmd.Env = e.work, append(os.Environ(), append(e.vars, "XDG_CONFIG_HOME="+cfgDir)...)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return code, string(out)
}

func (e *env) stateDir() string {
	for _, v := range e.vars {
		if d, ok := strings.CutPrefix(v, "XDG_STATE_HOME="); ok {
			return filepath.Join(d, "idem")
		}
	}
	e.t.Fatal("no XDG_STATE_HOME")
	return ""
}

// A machine that stays busy refuses the run with exit 3: nothing is recorded as a failed gate or a pass, so the
// last good record and any status stay as they were (design §4.8.5, Review Focus 6).
func TestEnforceRefusesABusyMachineWithExit3AndNoRecord(t *testing.T) {
	e := setupEnv(t, nil, true)
	e.commit("limits.txt")
	os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte("version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: "+fakeDigest+"\n  platforms: {linux/arm64: "+fakeDigest+"}\nlimits: {queue: 1s}\njobs: {a: {steps: [{run: 'true'}]}}\n"), 0o644)
	e.mustGit("add", ".idem.yml")
	e.mustGit("commit", "-q", "-m", "queue 1s")
	head := e.mustGit("rev-parse", "HEAD")

	// Another idem job (this test process stays alive) holds far more than the machine has.
	st := sched.Store{Dir: filepath.Join(e.stateDir(), "sched")}
	h, err := st.Register(lock.Holder{PID: os.Getpid(), RunID: "other", Repo: "gamma", Sha: "deadbeef"}, sched.OnHost, sched.Pool{CPU: 100000, Mem: 1 << 50})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()

	code, out := e.idemRun("scheduler: enforce\n", "--native")
	if code != 3 || !strings.Contains(out, "machine busy") || !strings.Contains(out, "gamma") {
		t.Fatalf("exit %d, want 3 with the holders named:\n%s", code, out)
	}
	runs, err := e.store().Runs(head)
	if err != nil || len(runs) != 0 {
		t.Errorf("a refused run left records: %v %v", runs, err)
	}
	ls, _ := metrics.Read(filepath.Join(e.stateDir(), "metrics"), time.Now().Add(-time.Hour))
	busy := 0
	for _, l := range ls {
		if l.Outcome == sched.OutcomeBusy {
			busy++
		}
	}
	if busy != 2 { // the job's line and the run's line
		t.Errorf("%d machine-busy lines: %+v", busy, ls)
	}

	// The same machine in observe mode runs the job: only enforce refuses.
	code, out = e.idemRun("scheduler: observe\n", "--native")
	if code != 0 {
		t.Errorf("observe: exit %d\n%s", code, out)
	}
}
