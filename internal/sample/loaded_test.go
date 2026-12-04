package sample

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A snapshot taken under synthetic load (testdata/README.md): load average near 60 on 12 cores, no idle CPU, memory
// pressure "warn", one container using about 5 cores next to an unrelated one.
const loaded = "darwin-arm64-loaded-a"

func TestLoadedHostParses(t *testing.T) {
	s, err := ParseSysctl(fixture(t, loaded, "sysctl_uptime.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if s.NCPU != 12 || !near(s.Load1, 58.96) || s.MemPressure != 2 {
		t.Errorf("sysctl %+v: a load of five times the cores must parse as is", s)
	}
	m, err := ParseMemoryPressure(fixture(t, loaded, "memory_pressure.txt"))
	if err != nil || m.FreePercent != 45 || m.PageSize != 16384 || m.SwapOuts != 643884 {
		t.Errorf("memory pressure %+v, %v", m, err)
	}
}

func TestLoadedTopHasTwoSamplesAndParsesTheLast(t *testing.T) {
	top := fixture(t, loaded, "top_header.txt")
	if n := strings.Count(top, "CPU usage:"); n != 2 {
		t.Fatalf("`top -l 2 -s 1` gave %d CPU usage lines, want 2", n)
	}
	// Both samples are saturated here (0.0% idle), so this checks that a saturated host is a full pool, not an error.
	if v, err := ParseTopCPU(top); err != nil || !near(v, 1) {
		t.Errorf("busy = %v, %v", v, err)
	}
}

func TestLoadedDockerTotals(t *testing.T) {
	st, err := ParseDockerStats(fixture(t, loaded, "docker_stats.json"))
	if err != nil || len(st) != 2 {
		t.Fatalf("%+v %v", st, err)
	}
	var cpu float64
	var mem int64
	for _, c := range st {
		cpu += c.CPU
		mem += c.Mem
	}
	// 492.30% + 71.79%: a container may use more than one core, and the cores add up.
	if !near(cpu, 4.923+0.7179) {
		t.Errorf("cpu %v, want 5.6409 cores", cpu)
	}
	mib, gib := float64(1<<20), float64(1<<30)
	if want := int64(1.023*mib + 7.312*gib); mem < want-2<<20 || mem > want+2<<20 {
		t.Errorf("mem %d, want about %d", mem, want)
	}
	if st[0].Name != "idem-fixture-burn" || !near(st[0].CPU, 4.923) {
		t.Errorf("%+v", st[0])
	}
}

func TestLoadedVMFootprint(t *testing.T) {
	cpu, mem := ParsePS(fixture(t, loaded, "ps_top.txt"), "Virtualization.VirtualMachine")
	if !near(cpu, 2.606) || mem != 4434496*1024 {
		t.Errorf("vm host cpu %v mem %d", cpu, mem)
	}
}

func TestTakeDarwinUnderLoad(t *testing.T) {
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "sysctl":
			return []byte(fixture(t, loaded, "sysctl_uptime.txt")), nil
		case name == "memory_pressure":
			return []byte(fixture(t, loaded, "memory_pressure.txt")), nil
		case name == "top":
			return []byte(fixture(t, loaded, "top_header.txt")), nil
		case name == "ps":
			return []byte(fixture(t, loaded, "ps_top.txt")), nil
		case name == "docker" && args[0] == "info":
			return []byte(fixture(t, loaded, "docker_info.txt")), nil
		case name == "docker" && args[0] == "stats":
			return []byte(fixture(t, loaded, "docker_stats.json")), nil
		case name == "docker" && args[0] == "ps":
			return []byte("0935c68a4e02\tr-1\nb7dbf30daf27\t\n"), nil
		}
		return nil, errors.New("unexpected command " + name + " " + strings.Join(args, " "))
	}
	s, err := TakeWith(context.Background(), Options{OS: "darwin", Run: run, Now: func() time.Time { return time.Unix(1000, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	if !near(s.Host.CPU, 12) || s.HostCap.CPU != 12 {
		t.Errorf("a saturated host: cpu %v of %v", s.Host.CPU, s.HostCap.CPU)
	}
	memsize := float64(34359738368)
	if want := int64(memsize * 55 / 100); s.Host.Mem != want {
		t.Errorf("host mem %d, want %d", s.Host.Mem, want)
	}
	if !near(s.Load1, 58.96) || s.MemPressure != 2 {
		t.Errorf("load %v pressure %d", s.Load1, s.MemPressure)
	}
	if !near(s.VM.CPU, 4.923+0.7179) || s.VMCap.CPU != 12 {
		t.Errorf("vm %+v cap %+v", s.VM, s.VMCap)
	}
	if !near(s.VMHost.CPU, 2.606) {
		t.Errorf("vm host %+v", s.VMHost)
	}
	by := map[string]float64{}
	st, err := Options{OS: "darwin", Run: run}.ContainerStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for r, p := range ByRun(st) {
		by[r] = p.CPU
	}
	if len(by) != 1 || !near(by["r-1"], 4.923) {
		t.Errorf("idem's share of the VM: %v", by)
	}
}
