package sample

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeMac answers the commands Take runs with the captured gamma output (and delta's ps, which gamma lacks).
func fakeMac(t *testing.T, dockerErr error) Runner {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "sysctl":
			return []byte(fixture(t, gamma, "sysctl_uptime.txt")), nil
		case name == "memory_pressure":
			return []byte(fixture(t, gamma, "memory_pressure.txt")), nil
		case name == "top":
			return []byte(fixture(t, gamma, "top_header.txt")), nil
		case name == "ps":
			return []byte(fixture(t, delta, "ps_top.txt")), nil
		case name == "docker" && dockerErr != nil:
			return nil, dockerErr
		case name == "docker" && args[0] == "info":
			return []byte(fixture(t, gamma, "docker_info.txt")), nil
		case name == "docker" && args[0] == "stats":
			return []byte(fixture(t, gamma, "docker_stats.json")), nil
		case name == "docker" && args[0] == "ps":
			return []byte("b7dbf30daf27\t\n"), nil
		}
		return nil, errors.New("unexpected command " + name + " " + strings.Join(args, " "))
	}
}

func TestTakeDarwin(t *testing.T) {
	s, err := TakeWith(context.Background(), Options{OS: "darwin", Run: fakeMac(t, nil), Now: func() time.Time { return time.Unix(1000, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	if s.HostCap.CPU != 12 || s.HostCap.Mem != 34359738368 {
		t.Errorf("host cap %+v", s.HostCap)
	}
	if !near(s.Host.CPU, 0.324*12) {
		t.Errorf("host cpu %v", s.Host.CPU)
	}
	if want := int64(22677427322); s.Host.Mem != want {
		t.Errorf("host mem %d, want %d (100 − free%%)", s.Host.Mem, want)
	}
	if s.MemPressure != 2 || !near(s.Load1, 5.78) {
		t.Errorf("pressure %d load %v", s.MemPressure, s.Load1)
	}
	if s.VMCap.CPU != 12 || s.VMCap.Mem != 18830118912 || !near(s.VM.CPU, 0.3688) || s.VM.Mem != 8746700898 {
		t.Errorf("vm %+v cap %+v", s.VM, s.VMCap)
	}
	if !near(s.VMHost.CPU, 0.362) || s.VMHost.Mem != 2662832*1024 {
		t.Errorf("vm host %+v", s.VMHost)
	}
	if s.SwapOutBytesPerSec != 0 {
		t.Errorf("no state file, so no rate: %v", s.SwapOutBytesPerSec)
	}
	if !s.At.Equal(time.Unix(1000, 0)) {
		t.Errorf("At = %v", s.At)
	}
}

func TestTakeDarwinSwapRateFromStateFile(t *testing.T) {
	state := filepath.Join(t.TempDir(), "sub", "samples.json")
	now := time.Unix(1000, 0)
	run := fakeMac(t, nil)
	o := Options{OS: "darwin", Run: run, StateFile: state, Now: func() time.Time { return now }}
	if s, _ := TakeWith(context.Background(), o); s.SwapOutBytesPerSec != 0 {
		t.Fatalf("first reading has no rate: %v", s.SwapOutBytesPerSec)
	}
	// Ten seconds later, 1000 more pages (16 KiB each) have been swapped out.
	now = now.Add(10 * time.Second)
	bumped := func(c context.Context, name string, a ...string) ([]byte, error) {
		b, err := run(c, name, a...)
		if name == "memory_pressure" {
			b = []byte(strings.Replace(string(b), "Swapouts: 77584160", "Swapouts: 77585160", 1))
		}
		return b, err
	}
	o.Run = bumped
	s, err := TakeWith(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if want := 1000.0 * 16384 / 10; !near(s.SwapOutBytesPerSec, want) {
		t.Errorf("swap rate %v, want %v", s.SwapOutBytesPerSec, want)
	}
	// A counter that went backwards (a reboot) is no rate, not a negative one.
	now = now.Add(10 * time.Second)
	o.Run = run
	if s, _ := TakeWith(context.Background(), o); s.SwapOutBytesPerSec != 0 {
		t.Errorf("counter reset gave %v", s.SwapOutBytesPerSec)
	}
}

func TestTakeKeepsTheHostWhenDockerFails(t *testing.T) {
	s, err := TakeWith(context.Background(), Options{OS: "darwin", Run: fakeMac(t, errors.New("Cannot connect to the Docker daemon"))})
	if err == nil || !strings.Contains(err.Error(), "docker") || !strings.Contains(err.Error(), "Cannot connect") {
		t.Fatalf("err = %v", err)
	}
	if s.HostCap.CPU != 12 || s.VMCap.CPU != 0 {
		t.Errorf("want the host reading and no VM capacity: %+v", s)
	}
}

func TestTakeLinux(t *testing.T) {
	files := map[string]string{
		"/proc/meminfo": "MemTotal: 16000000 kB\nMemAvailable: 4000000 kB\n",
		"/proc/loadavg": "2.50 2.00 1.00 1/100 5\n",
		"/proc/vmstat":  "pswpout 10\n",
	}
	reads := 0
	o := Options{
		OS: "linux", Interval: time.Millisecond,
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			switch args[0] {
			case "info":
				return []byte("4 8000000000"), nil
			default:
				return nil, nil
			}
		},
		ReadFile: func(p string) ([]byte, error) {
			if p == "/proc/stat" {
				reads++
				if reads == 1 {
					return []byte("cpu 100 0 100 700 100 0 0 0 0 0\n"), nil
				}
				return []byte("cpu 200 0 200 750 150 0 0 0 0 0\n"), nil // deltas: busy 200 of total 300
			}
			if s, ok := files[p]; ok {
				return []byte(s), nil
			}
			return nil, os.ErrNotExist
		},
	}
	s, err := TakeWith(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if !near(s.Host.CPU/s.HostCap.CPU, 2.0/3) {
		t.Errorf("host cpu %v of %v", s.Host.CPU, s.HostCap.CPU)
	}
	if s.HostCap.Mem != 16000000*1024 || s.Host.Mem != 12000000*1024 || !near(s.Load1, 2.5) || s.MemPressure != 1 {
		t.Errorf("%+v", s)
	}
	if s.VMCap.CPU != 4 || s.VMCap.Mem != 8000000000 {
		t.Errorf("vm cap %+v", s.VMCap)
	}
}

func TestByRunSkipsOthersContainers(t *testing.T) {
	m := ByRun([]RunStat{
		{ContainerStat{CPU: 1, Mem: 10}, "r1"},
		{ContainerStat{CPU: 2, Mem: 20}, "r1"},
		{ContainerStat{CPU: 9, Mem: 90}, ""},
	})
	if len(m) != 1 || m["r1"].CPU != 3 || m["r1"].Mem != 30 {
		t.Errorf("%v", m)
	}
}

func TestUnsupportedOS(t *testing.T) {
	if _, err := TakeWith(context.Background(), Options{OS: "plan9", Run: fakeMac(t, errors.New("x"))}); err == nil || !strings.Contains(err.Error(), "plan9") {
		t.Errorf("%v", err)
	}
}

func TestSwapBaselineOnlyAdvancesAfterASecond(t *testing.T) {
	state := filepath.Join(t.TempDir(), "s.json")
	now := time.Unix(1000, 0)
	o := Options{StateFile: state, Now: func() time.Time { return now }}
	o.swapRate(100, 16384)
	now = now.Add(300 * time.Millisecond)
	if o.swapRate(200, 16384) != 0 {
		t.Fatal("under a second is no rate")
	}
	now = now.Add(1 * time.Second) // 1.3 s since the baseline, which the quick reading must not have moved
	if got, want := o.swapRate(1100, 16384), 1000.0*16384/1.3; !near(got, want) {
		t.Errorf("rate %v, want %v", got, want)
	}
}

func TestSwapRateUnderASecondKeepsTheLastMeasuredRate(t *testing.T) {
	state := filepath.Join(t.TempDir(), "s.json")
	now := time.Unix(1000, 0)
	o := Options{StateFile: state, Now: func() time.Time { return now }}
	o.swapRate(100, 4096)
	now = now.Add(2 * time.Second)
	want := 1000.0 * 4096 / 2
	if got := o.swapRate(1100, 4096); !near(got, want) {
		t.Fatalf("rate %v, want %v", got, want)
	}
	now = now.Add(200 * time.Millisecond)
	if got := o.swapRate(1200, 4096); !near(got, want) {
		t.Errorf("a quick second reader must see the last rate, not 0: %v", got)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(state), ".samples-*"))
	if len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}
