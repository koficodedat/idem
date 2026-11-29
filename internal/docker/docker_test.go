//go:build docker

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	if err := d.CreateRunNetwork(ctx, "idem-"+run, d.labels(run, os.Getpid())); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.RemoveNetwork(context.Background(), "idem-"+run) })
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
		Name: "idem-" + run + "-a", Image: busybox, Workdir: "/work", NetName: "idem-" + run,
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

func TestInternalNetworkHasInterfaceButNoRoute(t *testing.T) {
	d, run, ctx := setup(t)
	var log bytes.Buffer
	code, _ := d.Run(ctx, RunSpec{Name: "idem-" + run + "-net", Image: busybox, NetName: "idem-" + run, Labels: d.labels(run, os.Getpid()),
		Script: "wget -q -T 3 -O /dev/null http://1.1.1.1 && echo REACHED; ip -o addr | grep -q eth0 && echo IFACE; (nc -l -p 9999 >/dev/null &) ; sleep 0.3; echo hi | nc 127.0.0.1 9999 && echo LOOPBACK"}, &log)
	_ = d.Remove(ctx, []string{"idem-" + run + "-net"}, nil)
	if strings.Contains(log.String(), "REACHED") {
		t.Error("internal network reached the internet")
	}
	if !strings.Contains(log.String(), "IFACE") {
		t.Error("no network interface: browsers would report offline")
	}
	if !strings.Contains(log.String(), "LOOPBACK") {
		t.Errorf("loopback failed (code %d): %s", code, log.String())
	}
}

func TestCancelKillsContainer(t *testing.T) {
	d, run, ctx := setup(t)
	cctx, cancel := context.WithCancel(ctx)
	name := "idem-" + run + "-sleep"
	go func() { time.Sleep(time.Second); cancel() }()
	start := time.Now()
	_, err := d.Run(cctx, RunSpec{Name: name, Image: busybox, NetName: "idem-" + run, Script: "sleep 60", Labels: d.labels(run, os.Getpid())}, &bytes.Buffer{})
	if err == nil || time.Since(start) > 20*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
	if running, _ := d.RunningForRun(ctx, run); running {
		t.Error("container still running after cancel")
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

func TestJobsOnTheRunNetworkCantReachEachOther(t *testing.T) {
	d, run, ctx := setup(t)
	server := "idem-" + run + "-srv"
	if _, err := d.output(ctx, nil, append(append([]string{"run", "-d", "--name", server, "--network", "idem-" + run}, LabelArgs(d.labels(run, os.Getpid()))...), busybox, "sh", "-c", "while true; do echo hi | nc -l -p 8080; done")...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Remove(context.Background(), []string{server}, nil) })
	ip, err := d.output(ctx, nil, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", server)
	if err != nil || ip == "" {
		t.Fatalf("server ip %q: %v", ip, err)
	}
	var log bytes.Buffer
	d.Run(ctx, RunSpec{Name: "idem-" + run + "-cli", Image: busybox, NetName: "idem-" + run, Labels: d.labels(run, os.Getpid()),
		Script: "nc -w 3 " + ip + " 8080 </dev/null | grep -q hi && echo REACHED || echo isolated"}, &log)
	d.Remove(ctx, []string{"idem-" + run + "-cli"}, nil)
	if !strings.Contains(log.String(), "isolated") {
		t.Errorf("a container reached another on the run network: %s", log.String())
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
