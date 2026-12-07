//go:build docker

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Busybox 1.37, pinned by index digest.
const busybox = "busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

func setup(t *testing.T) (*CLI, string, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	d := &CLI{Host: "idem-test-" + fmt.Sprint(time.Now().UnixNano())}
	if !d.HasImage(ctx, busybox) {
		if err := d.Pull(ctx, busybox, os.Stderr); err != nil {
			t.Fatal(err)
		}
	}
	run := fmt.Sprintf("t%d", time.Now().UnixNano())
	if err := d.StartNetHolder(ctx, "idem-"+run+"-net", d.labels(run, os.Getpid())); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Remove(context.Background(), []string{"idem-" + run + "-net"}, nil) })
	return d, run, ctx
}

func (d *CLI) labels(run string, pid int) map[string]string {
	return map[string]string{LabelRun: run, LabelPID: fmt.Sprint(pid), LabelHost: d.Host}
}

func tarOf(t *testing.T, files map[string]string) *bytes.Buffer {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	return &buf
}

func TestVolumeRunCopyOut(t *testing.T) {
	d, run, ctx := setup(t)
	vol := "idem-" + run
	if err := d.VolumeFromTar(ctx, vol, d.labels(run, os.Getpid()), busybox, tarOf(t, map[string]string{"in.txt": "hello"})); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	code, err := d.Run(ctx, RunSpec{
		Name: "idem-" + run + "-a", Image: busybox, Workdir: "/work", NetHolder: "idem-" + run + "-net",
		Script: "cat in.txt && mkdir -p out && echo built > out/x && exit 3",
		Mounts: []Mount{{Source: vol, Target: "/work", Volume: true}}, Labels: d.labels(run, os.Getpid()),
	}, &log)
	if err != nil || code != 3 || !strings.Contains(log.String(), "hello") {
		t.Fatalf("code %d err %v log %q", code, err, log.String())
	}
	host := t.TempDir()
	if err := d.CopyOut(ctx, "idem-"+run+"-a", "/work/out", host); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(host, "out", "x")); string(b) != "built\n" {
		t.Errorf("copied %q", b)
	}
	if err := d.CopyOut(ctx, "idem-"+run+"-a", "/work/missing", host); err != nil {
		t.Errorf("missing artifact path: %v", err)
	}
	if err := d.Remove(ctx, []string{"idem-" + run + "-a"}, []string{vol}); err != nil {
		t.Fatal(err)
	}
}

func TestNetHolderIsOnlineButReachesNothing(t *testing.T) {
	d, run, ctx := setup(t)
	// A service in the Docker host's own network namespace: a job must not reach it.
	vm := "idem-" + run + "-vmsvc"
	if _, err := d.output(ctx, nil, append(append([]string{"run", "-d", "--name", vm, "--network", "host"}, LabelArgs(d.labels(run, os.Getpid()))...), busybox, "sh", "-c", "while true; do echo vmsvc | nc -l -p 18099; done")...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Remove(context.Background(), []string{vm}, nil) })
	gw, _ := d.output(ctx, nil, "network", "inspect", "bridge", "--format", "{{range .IPAM.Config}}{{.Gateway}}{{end}}")
	// Positive control: the service answers from a container on the default bridge network.
	var ctl bytes.Buffer
	d.Run(ctx, RunSpec{Name: "idem-" + run + "-ctl", Image: busybox, Network: true, Labels: d.labels(run, os.Getpid()),
		Script: "for i in 1 2 3 4 5; do nc -w 2 " + gw + " 18099 </dev/null | grep -q vmsvc && { echo UP; exit; }; sleep 0.5; done"}, &ctl)
	_ = d.Remove(ctx, []string{"idem-" + run + "-ctl"}, nil)
	if !strings.Contains(ctl.String(), "UP") {
		t.Fatalf("control: host service not reachable from the bridge network (%s): %s", gw, ctl.String())
	}
	var log bytes.Buffer
	code, _ := d.Run(ctx, RunSpec{Name: "idem-" + run + "-probe", Image: busybox, NetHolder: "idem-" + run + "-net", Labels: d.labels(run, os.Getpid()),
		Script: "ip -o -4 addr | grep -q idem0 && echo IFACE; ip route | grep -q default && echo ROUTE; " +
			"wget -q -T 3 -O /dev/null http://1.1.1.1 && echo REACHED-INTERNET; " +
			"for h in " + gw + " 192.168.65.1 192.168.65.254 172.17.0.1; do nc -w 2 $h 18099 </dev/null | grep -q vmsvc && echo REACHED-HOST:$h; done; " +
			"(nc -l -p 9999 >/dev/null &) ; sleep 0.3; echo hi | nc 127.0.0.1 9999 && echo LOOPBACK; " +
			"grep -q 'nameserver 127.0.0.1' /etc/resolv.conf && echo DNS-LOCAL"}, &log)
	_ = d.Remove(ctx, []string{"idem-" + run + "-probe"}, nil)
	out := log.String()
	for _, want := range []string{"IFACE", "ROUTE", "LOOPBACK", "DNS-LOCAL"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s (code %d): %s", want, code, out)
		}
	}
	if strings.Contains(out, "REACHED") {
		t.Errorf("job reached something outside: %s", out)
	}
}

// Runs are isolated structurally: each run's jobs live in their own network namespace (the holder's), which
// has no interface that leads anywhere. Every holder uses the same dummy address, so an address-based probe
// can't tell runs apart; the test checks the namespaces instead, and that a run's jobs share their own.
func TestRunsHaveSeparateNamespaces(t *testing.T) {
	d, run, ctx := setup(t)
	other := run + "b"
	if err := d.StartNetHolder(ctx, "idem-"+other+"-net", d.labels(other, os.Getpid())); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Remove(context.Background(), []string{"idem-" + other + "-net"}, nil) })
	ns := func(name, holder string) string {
		var log bytes.Buffer
		d.Run(ctx, RunSpec{Name: name, Image: busybox, NetHolder: holder, Labels: d.labels(run, os.Getpid()),
			Script: "readlink /proc/self/ns/net"}, &log)
		d.Remove(ctx, []string{name}, nil)
		return strings.TrimSpace(log.String())
	}
	a1, a2 := ns("idem-"+run+"-ns1", "idem-"+run+"-net"), ns("idem-"+run+"-ns2", "idem-"+run+"-net")
	b := ns("idem-"+other+"-ns", "idem-"+other+"-net")
	if !strings.HasPrefix(a1, "net:[") || a1 != a2 {
		t.Fatalf("jobs of one run should share a namespace: %q %q", a1, a2)
	}
	if a1 == b {
		t.Errorf("two runs share a network namespace: %q", a1)
	}
}

func TestCancelKillsContainer(t *testing.T) {
	d, run, ctx := setup(t)
	cctx, cancel := context.WithCancel(ctx)
	name := "idem-" + run + "-sleep"
	go func() { time.Sleep(time.Second); cancel() }()
	start := time.Now()
	_, err := d.Run(cctx, RunSpec{Name: name, Image: busybox, NetHolder: "idem-" + run + "-net", Script: "sleep 60", Labels: d.labels(run, os.Getpid())}, &bytes.Buffer{})
	if err == nil || time.Since(start) > 20*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
	if state, _ := d.output(ctx, nil, "inspect", "--format", "{{.State.Running}}", name); state != "false" {
		t.Errorf("container still running after cancel (running=%q)", state)
	}
	_ = d.Remove(ctx, []string{name}, nil)
}

func TestReapOnlyDeadOwnHost(t *testing.T) {
	d, run, ctx := setup(t)
	deadPID := 1 << 30
	mine := "idem-" + run + "-dead"
	if _, err := d.output(ctx, nil, append(append([]string{"create", "--name", mine}, LabelArgs(d.labels(run, deadPID))...), busybox, "true")...); err != nil {
		t.Fatal(err)
	}
	live := "idem-" + run + "-live"
	d.output(ctx, nil, append(append([]string{"create", "--name", live}, LabelArgs(d.labels(run, os.Getpid()))...), busybox, "true")...)
	other := &CLI{Host: d.Host + "-other"}
	foreign := "idem-" + run + "-foreign"
	d.output(ctx, nil, append(append([]string{"create", "--name", foreign}, LabelArgs(other.labels(run, deadPID))...), busybox, "true")...)
	t.Cleanup(func() { d.Remove(context.Background(), []string{live, foreign, mine}, nil) })

	n, err := d.Reap(ctx, PIDAlive)
	if err != nil || n != 1 {
		t.Fatalf("reaped %d, %v; want 1", n, err)
	}
	exists := func(name string) bool { _, err := d.output(ctx, nil, "inspect", name); return err == nil }
	if exists(mine) {
		t.Error("dead container of this host not reaped")
	}
	if !exists(live) || !exists(foreign) {
		t.Error("reaped a live container or another host's container")
	}
}

// A waiter that finds a lease whose idem is gone reaps that run's containers only (design §4.8.3): another dead run's
// containers are left for a run's start to reap, and a live one is never touched.
func TestReapRunTakesOnlyThatRun(t *testing.T) {
	d, run, ctx := setup(t)
	deadPID := 1 << 30
	goneRun := run + "g" // setup's net holder carries run, with this test's live pid
	gone := "idem-" + goneRun + "-e2e"
	if _, err := d.output(ctx, nil, append(append([]string{"run", "--detach", "--name", gone}, LabelArgs(d.labels(goneRun, deadPID))...), busybox, "sleep", "60")...); err != nil {
		t.Fatal(err)
	}
	otherRun := run + "x"
	other := "idem-" + otherRun + "-e2e"
	d.output(ctx, nil, append(append([]string{"create", "--name", other}, LabelArgs(d.labels(otherRun, deadPID))...), busybox, "true")...)
	t.Cleanup(func() { d.Remove(context.Background(), []string{gone, other}, nil) })
	if running, err := d.RunningForRun(ctx, goneRun); err != nil || !running {
		t.Fatalf("fixture: running %v, %v", running, err)
	}
	n, err := d.ReapRun(ctx, goneRun, PIDAlive)
	if err != nil || n != 1 {
		t.Fatalf("reaped %d, %v; want 1", n, err)
	}
	if running, _ := d.RunningForRun(ctx, goneRun); running {
		t.Error("the gone run's container still runs")
	}
	if _, err := d.output(ctx, nil, "inspect", other); err != nil {
		t.Error("reaped another run's container")
	}
	if _, err := d.ReapRun(ctx, "", PIDAlive); err == nil {
		t.Error("an empty run id must be refused, not reap every run")
	}
}

func TestReapKeepsCacheVolumes(t *testing.T) {
	d, run, ctx := setup(t)
	cache := "idem-cache-" + run
	if _, err := d.output(ctx, nil, append(append([]string{"volume", "create"}, LabelArgs(map[string]string{LabelHost: d.Host, "idem.cache": "k"})...), cache)...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Remove(context.Background(), nil, []string{cache}) })
	if _, err := d.Reap(ctx, func(int) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := d.output(ctx, nil, "volume", "inspect", cache); err != nil {
		t.Error("reap removed a cache volume")
	}
}

func TestEntrypointIsOverridden(t *testing.T) {
	d, run, ctx := setup(t)
	img := "idem-test-entrypoint:" + run
	build := exec.CommandContext(ctx, "docker", "build", "-q", "-t", img, "-")
	build.Stdin = strings.NewReader("FROM " + busybox + "\nENTRYPOINT [\"echo\", \"ENTRYPOINT-RAN\"]\n")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", img).Run() })
	var log bytes.Buffer
	code, err := d.Run(ctx, RunSpec{Name: "idem-" + run + "-ep", Image: img, NetHolder: "idem-" + run + "-net", Labels: d.labels(run, os.Getpid()), Script: "echo STEP-RAN"}, &log)
	d.Remove(ctx, []string{"idem-" + run + "-ep"}, nil)
	if err != nil || code != 0 || !strings.Contains(log.String(), "STEP-RAN") || strings.Contains(log.String(), "ENTRYPOINT-RAN") {
		t.Errorf("code %d err %v log %q", code, err, log.String())
	}
}

func TestCancelBeforeStart(t *testing.T) {
	d, run, ctx := setup(t)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	name := "idem-" + run + "-early"
	start := time.Now()
	_, err := d.Run(cctx, RunSpec{Name: name, Image: busybox, NetHolder: "idem-" + run + "-net", Script: "sleep 60", Labels: d.labels(run, os.Getpid())}, &bytes.Buffer{})
	d.Remove(ctx, []string{name}, nil)
	if err == nil || time.Since(start) > 30*time.Second {
		t.Fatalf("err %v after %s: an early cancel must still stop the container", err, time.Since(start))
	}
}

func TestStepExitCode125IsTheStepsOwn(t *testing.T) {
	d, run, ctx := setup(t)
	code, err := d.Run(ctx, RunSpec{Name: "idem-" + run + "-125", Image: busybox, NetHolder: "idem-" + run + "-net", Labels: d.labels(run, os.Getpid()), Script: "exit 125"}, &bytes.Buffer{})
	d.Remove(ctx, []string{"idem-" + run + "-125"}, nil)
	if err != nil || code != 125 {
		t.Errorf("code %d err %v: a step's own 125 must be its exit code", code, err)
	}
}

func TestReapRemovesDeadRunsVolume(t *testing.T) {
	d, run, ctx := setup(t)
	vol := "idem-" + run + "-deadvol"
	if _, err := d.output(ctx, nil, append(append([]string{"volume", "create"}, LabelArgs(d.labels(run, 1<<30))...), vol)...); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Reap(ctx, PIDAlive); err != nil {
		t.Fatal(err)
	}
	if _, err := d.output(ctx, nil, "volume", "inspect", vol); err == nil {
		t.Error("dead run's volume not reaped")
		d.Remove(ctx, nil, []string{vol})
	}
}

// Every 10th sample of the property loop goes through a real `docker run`: only Docker says which --cpus values it
// takes. Each limit is first capped at the VM's CPUs, as Limits does.
func TestDockerTakesEveryCPUsFlag(t *testing.T) {
	_, _, ctx := setup(t)
	out, err := exec.CommandContext(ctx, "docker", "info", "-f", "{{.NCPU}}").Output()
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	ncpu, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range cpusSamples() {
		v = min(v, ncpu)
		flag := cpusFlag(v)
		checkCPUsFlag(t, v, flag)
		if i%10 != 0 {
			continue
		}
		if b, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "none", "--cpus", flag, busybox, "true").CombinedOutput(); err != nil {
			t.Errorf("docker refused --cpus %s (from %v): %v %s", flag, v, err, b)
		}
	}
}

// Real Docker: a run Docker refuses (a bad flag) or whose runtime cannot set the container up (a volume mounted
// over a file) is a StartError; a step that exits 125, 126 or 127 itself is not.
func TestStartErrorOnlyWhenTheContainerNeverStarted(t *testing.T) {
	d, run, ctx := setup(t)
	vol := "idem-" + run + "-overfile"
	t.Cleanup(func() { d.Remove(context.Background(), nil, []string{vol}) })
	for i, c := range []struct {
		name, shm, script string
		mount             []Mount
		code              int
		start             string // part of the StartError message; "" for the step's own exit
	}{
		{"docker refuses a flag", "lots", "true", nil, 125, `invalid argument "lots" for "--shm-size" flag`},
		{"the runtime cannot mount", "", "true", []Mount{{Source: vol, Target: "/etc/passwd", Volume: true}}, 125, "not a directory"},
		{"a step's own 125", "", "exit 125", nil, 125, ""},
		{"a step's own 126", "", "exit 126", nil, 126, ""},
		{"a step's own 127", "", "nosuch-command", nil, 127, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := fmt.Sprintf("idem-%s-start-%d", run, i)
			var log bytes.Buffer
			code, err := d.Run(ctx, RunSpec{Name: name, Image: busybox, Shm: c.shm, Mounts: c.mount, NetHolder: "idem-" + run + "-net", Labels: d.labels(run, os.Getpid()), Script: c.script}, &log)
			d.Remove(ctx, []string{name}, nil)
			var se *StartError
			switch {
			case c.start == "" && (err != nil || code != c.code):
				t.Errorf("code %d err %v, want the step's own %d\n%s", code, err, c.code, log.String())
			case c.start != "" && (!errors.As(err, &se) || se.Code != c.code || !strings.Contains(se.Msg, c.start)):
				t.Errorf("code %d err %v, want a StartError %d with %q\n%s", code, err, c.code, c.start, log.String())
			}
		})
	}
}
