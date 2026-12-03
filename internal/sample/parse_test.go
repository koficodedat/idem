package sample

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func fixture(t *testing.T, set, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", set, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const puhls, trigger = "darwin-arm64-idle-puhls", "darwin-arm64-idle-trigger"

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestParseSysctl(t *testing.T) {
	s, err := ParseSysctl(fixture(t, puhls, "sysctl_uptime.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if s.NCPU != 12 || s.MemSize != 34359738368 || !near(s.Load1, 5.78) || s.MemPressure != 2 {
		t.Errorf("%+v", s)
	}
	if _, err := ParseSysctl("nothing useful"); err == nil {
		t.Error("garbage accepted")
	}
}

func TestParseMemoryPressure(t *testing.T) {
	m, err := ParseMemoryPressure(fixture(t, puhls, "memory_pressure.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if m.FreePercent != 34 || m.PageSize != 16384 || m.SwapOuts != 77584160 {
		t.Errorf("%+v", m)
	}
	if _, err := ParseMemoryPressure("x"); err == nil {
		t.Error("garbage accepted")
	}
}

func TestParseTopCPU(t *testing.T) {
	v, err := ParseTopCPU(fixture(t, puhls, "top_header.txt"))
	if err != nil || !near(v, 0.324) {
		t.Errorf("busy = %v, %v", v, err)
	}
	two := "CPU usage: 50.0% user, 40.0% sys, 10.0% idle\nCPU usage: 5.0% user, 5.0% sys, 90.0% idle\n"
	if v, _ := ParseTopCPU(two); !near(v, 0.10) {
		t.Errorf("must use the last sample, got %v", v)
	}
	if _, err := ParseTopCPU("no"); err == nil {
		t.Error("garbage accepted")
	}
}

func TestParseDocker(t *testing.T) {
	info, err := ParseDockerInfo(fixture(t, puhls, "docker_info.txt"))
	if err != nil || info.CPUs != 12 || info.MemTot != 18830118912 {
		t.Errorf("%+v %v", info, err)
	}
	st, err := ParseDockerStats(fixture(t, puhls, "docker_stats.json"))
	if err != nil || len(st) != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	if st[0].ID != "b7dbf30daf27" || !near(st[0].CPU, 0.3688) || st[0].Mem != 8746700898 {
		t.Errorf("%+v", st[0])
	}
	if _, err := ParseDockerStats("not json"); err == nil {
		t.Error("garbage accepted")
	}
	if _, err := ParseDockerInfo("12"); err == nil {
		t.Error("short info accepted")
	}
}

func TestParseBytes(t *testing.T) {
	for in, want := range map[string]int64{"0B": 0, "512MB": 512e6, "1KiB": 1024, "1.5GiB": 3 << 29, "2kB": 2000, " 7 MiB ": 7 << 20} {
		if got, err := ParseBytes(in); err != nil || got != want {
			t.Errorf("%q = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "GiB", "5XB", "-1MB"} {
		if _, err := ParseBytes(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestParseDockerPS(t *testing.T) {
	m := ParseDockerPS("aaa\tr-1\nbbb\t\nccc\tr-2\n")
	if m["aaa"] != "r-1" || m["ccc"] != "r-2" {
		t.Errorf("%v", m)
	}
	if run, ok := m["bbb"]; !ok || run != "" {
		t.Errorf("an unlabelled container must be present with an empty run: %v", m)
	}
}

func TestParsePSFindsTheVM(t *testing.T) {
	cpu, mem := ParsePS(fixture(t, trigger, "ps_top.txt"), "Virtualization.VirtualMachine", "com.docker.virtualization")
	if !near(cpu, 0.362) || mem != 2662832*1024 {
		t.Errorf("cpu=%v mem=%d", cpu, mem)
	}
	if c, m := ParsePS(fixture(t, trigger, "ps_top.txt"), "no-such-process"); c != 0 || m != 0 {
		t.Errorf("%v %v", c, m)
	}
}

func TestProcParsers(t *testing.T) {
	busy, total, err := ParseProcStat("cpu  100 0 50 800 50 0 0 0 0 0\ncpu0 1 1 1 1 1\n")
	if err != nil || total != 1000 || busy != 150 {
		t.Errorf("busy=%d total=%d err=%v", busy, total, err)
	}
	tot, av, err := ParseMeminfo("MemTotal:       16000000 kB\nMemFree: 1 kB\nMemAvailable:    4000000 kB\n")
	if err != nil || tot != 16000000*1024 || av != 4000000*1024 {
		t.Errorf("%d %d %v", tot, av, err)
	}
	if n, err := ParseVMStat("nr_free 1\npswpout 42\n"); err != nil || n != 42 {
		t.Errorf("%d %v", n, err)
	}
	if v := ParseLoadavg("1.50 1.00 0.50 2/300 1234\n"); !near(v, 1.5) {
		t.Errorf("%v", v)
	}
	for _, f := range []func() error{
		func() error { _, _, e := ParseProcStat("x"); return e },
		func() error { _, _, e := ParseMeminfo("x"); return e },
		func() error { _, e := ParseVMStat("x"); return e },
	} {
		if f() == nil {
			t.Error("garbage accepted")
		}
	}
}

func TestParseDockerStatsSkipsAContainerWithNoReading(t *testing.T) {
	text := `{"ID":"a","Name":"x","CPUPerc":"--","MemUsage":"0B / 0B"}` + "\n" + `{"ID":"b","Name":"y","CPUPerc":"50.00%","MemUsage":"1GiB / 2GiB"}`
	st, err := ParseDockerStats(text)
	if err != nil || len(st) != 1 || st[0].ID != "b" {
		t.Errorf("%+v %v", st, err)
	}
}
