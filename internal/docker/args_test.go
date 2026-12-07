package docker

import (
	"math"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strconv"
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

// Design §4.8.4: a heavy container gets --cpu-shares 512 (cgroup v2 weight 59) beside its quota; a light one gets no
// flag and Docker's default weight. The --cpus format is unchanged.
func TestArgsCPUShares(t *testing.T) {
	base := RunSpec{Name: "n", Image: "i@sha256:aa", Script: "x", NetHolder: "h"}
	if joined := strings.Join(RunArgs(base), " "); strings.Contains(joined, "--cpu-shares") {
		t.Errorf("no weight asked, none expected: %s", joined)
	}
	s := base
	s.CPUs, s.CPUShares = 10.2, 512
	joined := strings.Join(RunArgs(s), " ")
	if !strings.Contains(joined, "--cpus 10.2 ") || !strings.Contains(joined, "--cpu-shares 512 ") {
		t.Errorf("want --cpus 10.2 and --cpu-shares 512: %s", joined)
	}
	if strings.Index(joined, "--cpu-shares") > strings.Index(joined, "i@sha256:aa") {
		t.Errorf("weight after the image: %s", joined)
	}
	s.CPUs = 0 // ceiling 100: the quota is the whole VM and is left out, the weight stays
	if joined := strings.Join(RunArgs(s), " "); strings.Contains(joined, "--cpus") || !strings.Contains(joined, "--cpu-shares 512 ") {
		t.Errorf("weight without a quota: %s", joined)
	}
}

// cpusFlag is the --cpus value RunArgs gives a container limited to cpus ("" without the flag).
func cpusFlag(cpus float64) string {
	args := RunArgs(RunSpec{Name: "n", Image: "i@sha256:aa", Script: "x", NetHolder: "h", CPUs: cpus})
	for i, a := range args {
		if a == "--cpus" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// checkCPUsFlag asserts what Docker needs of a --cpus value made from v: at most two decimals, never 0, and parsed
// back within 0.01 below v (rounded down), or 0.01 for anything smaller.
func checkCPUsFlag(t *testing.T, v float64, got string) {
	t.Helper()
	if _, frac, ok := strings.Cut(got, "."); ok && len(frac) > 2 {
		t.Errorf("--cpus %s for %v: more than two decimals", got, v)
	}
	p, err := strconv.ParseFloat(got, 64)
	if err != nil {
		t.Fatalf("--cpus %q for %v: %v", got, v, err)
	}
	want := math.Max(v, 0.01)
	if p < 0.01 || p > want+1e-9 || p <= want-0.01 {
		t.Errorf("--cpus %s for %v: want within 0.01 at or below %v", got, v, want)
	}
}

// A learned CPU ask is a raw float and Docker refuses more than nine decimals ("value is too precise"): the flag is
// rounded down to 0.01 core whatever the grant (design §4.8.4).
func TestRunArgsRoundsCPUsDownToHundredths(t *testing.T) {
	for _, c := range []struct {
		v    float64
		want string
	}{
		{1.5087000000000002, "1.5"},
		{3.0288999999999997, "3.02"},
		{1.3466999999999998, "1.34"},
		{4.2 * 0.7212, "3.02"},
		{2.5, "2.5"},
		{4, "4"},
		{0.85, "0.85"},
		{0.29, "0.29"}, // 0.29 × 100 is 28.999…: a plain floor would give 0.28
		{1.51, "1.51"},
		{0.001, "0.01"}, // never below Docker's 0.01, never 0
		{0.0099, "0.01"},
		{1e-300, "0.01"},
	} {
		got := cpusFlag(c.v)
		if got != c.want {
			t.Errorf("--cpus for %v = %q, want %q", c.v, got, c.want)
		}
		checkCPUsFlag(t, c.v, got)
	}
}

// Limits caps the CPU limit at the Docker VM's CPU count; rounding down keeps it there, even from just below.
func TestRunArgsCPUsStayWithinTheVM(t *testing.T) {
	for _, n := range []float64{1, 4, 12, 16} {
		if got := cpusFlag(n); got != strconv.Itoa(int(n)) {
			t.Errorf("--cpus for a limit of the VM's %v CPUs = %q", n, got)
		}
		for _, v := range []float64{n - 1e-12, math.Nextafter(n, 0), n - 0.004} {
			if p, _ := strconv.ParseFloat(cpusFlag(v), 64); p > n {
				t.Errorf("--cpus for %v = %v, above the VM's %v CPUs", v, p, n)
			}
		}
	}
}

// cpusSamples are 200 seeded random limits between 0.01 and 16 cores, the same on every run.
func cpusSamples() []float64 {
	r := rand.New(rand.NewPCG(4, 8))
	out := make([]float64, 200)
	for i := range out {
		out[i] = 0.01 + r.Float64()*15.99
	}
	return out
}

func TestRunArgsCPUsPropertyLoop(t *testing.T) {
	for _, v := range cpusSamples() {
		checkCPUsFlag(t, v, cpusFlag(v))
	}
}

// FormatCPUs is safe on its own: values no machine has (+Inf, 1e300, NaN) give a clamped, valid number.
func TestFormatCPUsClampsWhatNoMachineHas(t *testing.T) {
	for v, want := range map[float64]string{math.Inf(1): "1048576", 1e300: "1048576", 9.3e16: "1048576", math.NaN(): "0.01", -1: "0.01"} {
		if got := FormatCPUs(v); got != want {
			t.Errorf("FormatCPUs(%v) = %q, want %q", v, got, want)
		}
	}
}
