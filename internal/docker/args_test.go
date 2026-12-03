package docker

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestRunArgs(t *testing.T) {
	got := RunArgs(RunSpec{
		Name: "idem-r1-check", Image: "img@sha256:aa", Workdir: "/work", Script: "pnpm run check", NetHolder: "idem-r1-net",
		Env:    map[string]string{"TZ": "UTC", "HTTPS_PROXY": "http://proxy:3128"},
		Shm:    "1g",
		Mounts: []Mount{{Source: "idem-vol", Target: "/work", Volume: true}, {Source: "/host/ca.pem", Target: "/ca.pem"}},
		Labels: map[string]string{LabelRun: "r1", LabelPID: "42", LabelHost: "mac-1"},
	})
	joined := strings.Join(got, " ")
	for _, want := range []string{
		"run --name idem-r1-check --init --network container:idem-r1-net --shm-size 1g --workdir /work",
		"--env HTTPS_PROXY=http://proxy:3128",
		"--env HTTP_PROXY= ",
		"--env http_proxy= ",
		"--env TZ=UTC",
		"--label idem.host=mac-1 --label idem.pid=42 --label idem.run=r1",
		"--mount type=volume,source=idem-vol,target=/work",
		"--mount type=bind,source=/host/ca.pem,target=/ca.pem,readonly",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in\n%s", want, joined)
		}
	}
	if tail := got[len(got)-5:]; !reflect.DeepEqual(tail, []string{"--entrypoint", "sh", "img@sha256:aa", "-c", "pnpm run check"}) {
		t.Errorf("tail = %v", tail)
	}
	if slices.Contains(got, "--rm") {
		t.Error("--rm must not be used: artifacts are copied out after the job")
	}
	if again := RunArgs(RunSpec{Name: "idem-r1-check", Image: "img@sha256:aa", Workdir: "/work", Script: "pnpm run check", NetHolder: "idem-r1-net",
		Env: map[string]string{"HTTPS_PROXY": "http://proxy:3128", "TZ": "UTC"}, Shm: "1g",
		Mounts: []Mount{{Source: "idem-vol", Target: "/work", Volume: true}, {Source: "/host/ca.pem", Target: "/ca.pem"}},
		Labels: map[string]string{LabelHost: "mac-1", LabelRun: "r1", LabelPID: "42"}}); !reflect.DeepEqual(again, got) {
		t.Error("argv is not deterministic")
	}
}

func TestRunArgsNetwork(t *testing.T) {
	if slices.Contains(RunArgs(RunSpec{Name: "n", Image: "i", Script: "x", Network: true, NetHolder: "h"}), "container:h") {
		t.Error("network job got --network none")
	}
}

func TestPIDAlive(t *testing.T) {
	if !PIDAlive(1) {
		t.Error("pid 1 reported dead")
	}
	if PIDAlive(0) || PIDAlive(-5) || PIDAlive(1<<30) {
		t.Error("impossible pid reported alive")
	}
}

func TestNetHolderArgs(t *testing.T) {
	got := strings.Join(NetHolderArgs("idem-r1-net", map[string]string{LabelRun: "r1"}), " ")
	for _, want := range []string{"--network none", "--dns 127.0.0.1", "--cap-add NET_ADMIN", "--label idem.run=r1", NetHolderImage,
		"ip route add default dev idem0"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

func TestHostIDStableWithoutHostname(t *testing.T) {
	dir := t.TempDir()
	a, b := HostID(dir), HostID(dir)
	host, _ := os.Hostname()
	if a == "" || a != b {
		t.Errorf("host id %q then %q", a, b)
	}
	if host != "" && strings.Contains(a, host) {
		t.Errorf("host id %q contains the hostname", a)
	}
}

func TestRunArgsResourceLimits(t *testing.T) {
	base := RunSpec{Name: "n", Image: "i@sha256:aa", Script: "x", NetHolder: "h"}
	if joined := strings.Join(RunArgs(base), " "); strings.Contains(joined, "--cpus") || strings.Contains(joined, "--memory") {
		t.Errorf("no limits requested, none expected: %s", joined)
	}
	s := base
	s.CPUs, s.MemoryBytes = 2.5, 6<<30
	joined := strings.Join(RunArgs(s), " ")
	for _, want := range []string{"--cpus 2.5", "--memory 6442450944b"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	// The limits come before the image so docker reads them as options.
	if strings.Index(joined, "--memory") > strings.Index(joined, "i@sha256:aa") {
		t.Errorf("limits after the image: %s", joined)
	}
}
