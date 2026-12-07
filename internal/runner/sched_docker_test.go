//go:build docker

package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

// Real-Docker tests of the 0.4 scheduler: the hang rule (design §4.8.6), the heavy container's quota (§4.8.4) and a
// memory kill's one retry. Each skips on a Docker VM with fewer than four CPUs, uses the busybox image the other
// docker tests use, and leaves no container or volume behind.

// roomyMon is an enforce monitor on a machine of the Docker VM's size where no other process runs.
func roomyMon(t *testing.T, queue time.Duration) (*load.Monitor, string) {
	t.Helper()
	return otherLoadMon(t, dockerCPUs(t), sched.Pool{}, queue)
}

// metricsFor are the job lines of a monitor's metrics log for job, oldest first.
func metricsFor(t *testing.T, dir, job string) []metrics.Line {
	t.Helper()
	all, err := metrics.Read(dir+"/metrics", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var out []metrics.Line
	for _, l := range all {
		if l.Kind == metrics.KindJob && l.Job == job {
			out = append(out, l)
		}
	}
	return out
}

// isSlow reports whether the run is not tested because a clock or the hang rule stopped a job (a *SlowError).
func isSlow(res *Result, order []string) bool {
	var se *SlowError
	return errors.As(res.Untested(order), &se)
}

// localImage builds an image FROM the test image with dockerfile's lines after it, and points the config at it by
// its id (as TestNonRootImageOwnsItsWorkspace does).
func localImage(t *testing.T, o *Options, name, lines string) {
	t.Helper()
	img := name + ":" + o.RunID
	build := exec.Command("docker", "build", "-q", "-t", img, "-")
	build.Stdin = strings.NewReader("FROM busybox@" + busyboxIndex + "\n" + lines)
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", img).Run() })
	id, err := exec.Command("docker", "image", "inspect", "--format", "{{.Id}}", img).Output()
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	o.Config.Image.Ref = name
	for p := range o.Config.Image.Platforms {
		o.Config.Image.Platforms[p] = strings.TrimSpace(string(id))
	}
	if !o.Docker.HasImage(context.Background(), name+"@"+strings.TrimSpace(string(id))) {
		t.Fatalf("the test image isn't addressable as %s@%s", name, id)
	}
}

// A container that sleeps with no output, CPU or disk use is hung after its window: a failure with the network off
// (hung), not tested with it on (no progress). Windows are scaled to 10 s here (design §4.8.6).
func TestSleepingContainerIsHung(t *testing.T) {
	for _, net := range []bool{false, true} {
		t.Run(fmt.Sprintf("network %v", net), func(t *testing.T) {
			o, out := setup(t, fmt.Sprintf("  sleepy: {hang: 10s, network: %v, steps: [{run: 'sleep 600'}]}\n", net))
			mon, dir := roomyMon(t, 20*time.Second)
			o.Monitor = mon
			start := time.Now()
			res, err := Run(context.Background(), o)
			mon.Finish(load.RunEnd{OK: false})
			if err != nil || res.OK {
				t.Fatalf("%v %+v\n%s", err, res, out)
			}
			if took := time.Since(start); took > 45*time.Second {
				t.Errorf("took %s, want under 45s", took)
			}
			order := []string{"sleepy"}
			j := res.Jobs[0]
			if !j.Hung || j.Net != net {
				t.Errorf("job = %+v", j)
			}
			lines := metricsFor(t, dir, "sleepy")
			if len(lines) != 1 || !lines[0].Hung || lines[0].Net != net {
				t.Errorf("metrics lines %+v", lines)
			}
			if net {
				if got := res.Failed(order); len(got) != 0 {
					t.Errorf("Failed = %v: a hang with the network on is not a failure", got)
				}
				if !isSlow(res, order) || j.Stop != StopNoProgress {
					t.Errorf("want not tested, stop %q: %v %+v", StopNoProgress, res.Untested(order), j)
				}
				if len(lines) == 1 && lines[0].Stop != StopNoProgress {
					t.Errorf("metrics stop %q, want %q", lines[0].Stop, StopNoProgress)
				}
				return
			}
			if got := res.Failed(order); strings.Join(got, ",") != "sleepy" || !strings.Contains(j.Reason, "hung: no output, CPU or disk use for 10s") {
				t.Errorf("Failed = %v, reason %q", got, j.Reason)
			}
			if res.Untested(order) != nil || j.Stop != "" {
				t.Errorf("a hung job with the network off is a failure: %v %+v", res.Untested(order), j)
			}
		})
	}
}

// A container that spins in silence uses CPU, so it is not hung: it ends at its own timeout, not tested.
func TestBusySilentContainerIsNotHung(t *testing.T) {
	o, out := setup(t, "  busy: {hang: 10s, timeout: 25s, steps: [{run: 'while :; do :; done'}]}\n")
	mon, dir := roomyMon(t, 20*time.Second)
	o.Monitor = mon
	res, err := Run(context.Background(), o)
	mon.Finish(load.RunEnd{OK: false})
	if err != nil || res.OK {
		t.Fatalf("%v %+v\n%s", err, res, out)
	}
	j := res.Jobs[0]
	if j.Hung || j.Stop != StopTimeout || !isSlow(res, []string{"busy"}) {
		t.Errorf("job = %+v", j)
	}
	if lines := metricsFor(t, dir, "busy"); len(lines) != 1 || lines[0].Hung || lines[0].Stop != StopTimeout {
		t.Errorf("metrics lines %+v", lines)
	}
}

// The hang rule reads the container of the step that runs, not the job's first one or a gap between steps; an
// image without cat is never read, so the job is never hung and ends at its timeout; a step that writes to disk and
// prints nothing makes progress (design §4.8.6).
func TestHangReadsTheStepContainer(t *testing.T) {
	t.Run("second step", func(t *testing.T) {
		o, out := setup(t, "  two: {hang: 10s, steps: [{run: 'true'}, {run: 'echo second; sleep 600'}]}\n")
		mon, _ := roomyMon(t, 20*time.Second)
		o.Monitor = mon
		res, err := Run(context.Background(), o)
		mon.Finish(load.RunEnd{OK: false})
		if err != nil || res.OK {
			t.Fatalf("%v %+v\n%s", err, res, out)
		}
		j := res.Jobs[0]
		if !j.Hung || strings.Join(res.Failed([]string{"two"}), ",") != "two" {
			t.Fatalf("job = %+v", j)
		}
		// Step 1 ended at once, and the window runs from the output of step 2.
		if j.Ran < 10*time.Second {
			t.Errorf("hung after %s, before its window of 10s", j.Ran)
		}
		if !strings.Contains(readLog(t, o.LogDir, "two"), "second") {
			t.Errorf("log lacks the second step's output")
		}
	})
	t.Run("no cat", func(t *testing.T) {
		o, out := setup(t, "  blind: {hang: 10s, timeout: 25s, steps: [{run: 'sleep 600'}]}\n")
		localImage(t, &o, "idem-test-nocat", "RUN rm /bin/cat\n")
		mon, _ := roomyMon(t, 20*time.Second)
		o.Monitor = mon
		res, err := Run(context.Background(), o)
		mon.Finish(load.RunEnd{OK: false})
		if err != nil || res.OK {
			t.Fatalf("%v %+v\n%s", err, res, out)
		}
		if j := res.Jobs[0]; j.Hung || j.Stop != StopTimeout || !isSlow(res, []string{"blind"}) {
			t.Errorf("job = %+v", j)
		}
		if !strings.Contains(readLog(t, o.LogDir, "blind"), "no hang detection") {
			t.Errorf("log does not say there was no hang detection:\n%s", readLog(t, o.LogDir, "blind"))
		}
	})
	t.Run("silent disk writes", func(t *testing.T) {
		script := "i=0; while [ $i -lt 100 ]; do dd if=/dev/zero of=/work/f bs=1M count=1 oflag=direct 2>/dev/null; sleep 2; i=$((i+1)); done"
		o, out := setup(t, "  writer: {hang: 10s, timeout: 25s, steps: [{run: '"+script+"'}]}\n")
		mon, _ := roomyMon(t, 20*time.Second)
		o.Monitor = mon
		res, err := Run(context.Background(), o)
		mon.Finish(load.RunEnd{OK: false})
		if err != nil || res.OK {
			t.Fatalf("%v %+v\n%s", err, res, out)
		}
		if j := res.Jobs[0]; j.Hung || j.Stop != StopTimeout || !isSlow(res, []string{"writer"}) {
			t.Errorf("job = %+v", j)
		}
	})
}

// inspectLimits is a container's HostConfig NanoCpus, CpuShares and Memory.
func inspectLimits(t *testing.T, container string) (nano float64, shares int, mem int64) {
	t.Helper()
	b, err := exec.Command("docker", "inspect", "-f", "{{.HostConfig.NanoCpus}} {{.HostConfig.CpuShares}} {{.HostConfig.Memory}}", container).Output()
	if err != nil {
		t.Fatalf("docker inspect %s: %v", container, err)
	}
	f := strings.Fields(string(b))
	if len(f) != 3 {
		t.Fatalf("inspect: %q", b)
	}
	nano, _ = strconv.ParseFloat(f[0], 64)
	shares, _ = strconv.Atoi(f[1])
	mem, _ = strconv.ParseInt(f[2], 10, 64)
	return
}

// containersOf lists the names of the run's containers whose name starts with prefix, kept or not.
func containersOf(t *testing.T, runID, prefix string) []string {
	t.Helper()
	b, err := exec.Command("docker", "ps", "-a", "--filter", "label="+docker.LabelRun+"="+runID, "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	var out []string
	for _, n := range strings.Fields(string(b)) {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	return out
}

// A light job gets its CPU beside a heavy one. The heavy job runs one busy thread per VM CPU under its quota and
// 512 shares; the light job's one busy thread, in its own container with no limit, still gets nearly a whole core,
// which it reads from its own cgroup's cpu.stat (design §4.8.4).
func TestLightJobGetsItsCPUBesideAHeavyOne(t *testing.T) {
	n := dockerCPUs(t)
	heavy := fmt.Sprintf("i=0; while [ $i -lt %d ]; do ( while :; do :; done ) & i=$((i+1)); done; sleep 11; kill $(jobs -p)", n)
	light := `      - run: |
          sleep 2
          a=$(sed -n 's/^usage_usec //p' /sys/fs/cgroup/cpu.stat)
          ( while :; do :; done ) &
          p=$!
          sleep 5
          b=$(sed -n 's/^usage_usec //p' /sys/fs/cgroup/cpu.stat)
          kill $p
          echo used=$((b-a))
`
	o, out := setup(t, "  hog:\n    heavy: true\n    weight: {mem: 256m}\n    steps: [{run: '"+heavy+"'}]\n"+
		"  lite:\n    weight: {mem: 128m}\n    steps:\n"+light)
	mon, _ := roomyMon(t, 30*time.Second)
	o.Monitor, o.Parallel = mon, 2
	res, err := Run(context.Background(), o)
	mon.Finish(load.RunEnd{OK: err == nil && res.OK})
	if err != nil || !res.OK {
		t.Fatalf("%v %+v\n%s", err, res, out)
	}
	log := readLog(t, o.LogDir, "lite")
	// The log echoes the script first, so the reading is the last "used=".
	i := strings.LastIndex(log, "used=")
	if i < 0 {
		t.Fatalf("no reading in the light job's log:\n%s", log)
	}
	usec, err := strconv.ParseFloat(strings.Fields(log[i+len("used="):])[0], 64)
	if err != nil {
		t.Fatal(err)
	}
	if cores := usec / 5e6; cores < 0.85 {
		t.Errorf("the light job got %.2f cores over 5 s beside a heavy job of %d threads, want at least 0.85", cores, n)
	} else {
		t.Logf("the light job got %.2f cores beside %d heavy threads", cores, n)
	}
}

// A container killed for memory is retried once, admitted for 1.5 times the memory: the first attempt had its --memory
// at 125% of 64m, the second of 96m. A second kill ends the run: it is refused (exit 3 in the CLI), and the metrics
// lines say oom for attempt 0 and 1. Exactly two containers started (design §4.8.6). In observe nothing limits memory
// (Limits is zero), so a kill cannot be provoked there.
func TestOOMKilledJobIsRetriedOnce(t *testing.T) {
	o, out := setup(t, "  hog:\n    weight: {mem: 64m}\n    steps: [{run: 'tail /dev/zero'}]\n")
	mon, dir := roomyMon(t, 20*time.Second)
	o.Monitor, o.Keep = mon, true
	t.Cleanup(func() { removeKept(t, o.RunID) })
	res, err := Run(context.Background(), o)
	mon.Finish(load.RunEnd{OK: false})
	if !load.IsRefusal(err) {
		t.Fatalf("err = %v, want a refusal (a second memory kill ends the run)\n%s", err, out)
	}
	if res == nil || len(res.Jobs) != 1 || !res.Jobs[0].Resource || res.Jobs[0].Fatal == nil {
		t.Fatalf("job = %+v", res)
	}
	names := containersOf(t, o.RunID, "idem-"+o.RunID+"-hog-")
	if len(names) != 2 {
		t.Fatalf("containers %v, want exactly two", names)
	}
	want := map[string]int64{"idem-" + o.RunID + "-hog-0": int64(1.25 * 64 << 20), "idem-" + o.RunID + "-hog-1000": int64(1.25 * 96 << 20)}
	for _, name := range names {
		_, _, mem := inspectLimits(t, name)
		if w, ok := want[name]; !ok || mem != w {
			t.Errorf("%s has --memory %d, want %d (names %v)", name, mem, w, want)
		}
	}
	lines := metricsFor(t, dir, "hog")
	if len(lines) != 2 {
		t.Fatalf("metrics lines %+v, want two", lines)
	}
	for i, l := range lines {
		if !l.OOM || l.Attempt != i {
			t.Errorf("line %d: oom %v attempt %d, want oom true attempt %d", i, l.OOM, l.Attempt, i)
		}
	}
}
