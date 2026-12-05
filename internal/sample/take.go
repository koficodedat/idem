package sample

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/sched"
)

// Runner runs a command and returns its stdout.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Options are Take's inputs. The zero value reads this machine; tests replace Run, ReadFile and Now.
type Options struct {
	OS       string // default runtime.GOOS: darwin or linux
	Run      Runner
	ReadFile func(string) ([]byte, error)
	Now      func() time.Time
	// StateFile keeps the last swap-out count so the next reading can give a rate. Empty means no rate (0).
	StateFile string
	// Interval is how long the CPU reading covers on Linux (two /proc/stat reads). Default 1 s. macOS's
	// `top -l 2 -s 1` takes one second by itself.
	Interval time.Duration
}

func (o Options) os() string {
	if o.OS != "" {
		return o.OS
	}
	return runtime.GOOS
}

func (o Options) run(ctx context.Context, name string, args ...string) (string, error) {
	r := o.Run
	if r == nil {
		r = ExecRun
	}
	b, err := r(ctx, name, args...)
	return string(b), err
}

func (o Options) read(path string) (string, error) {
	f := o.ReadFile
	if f == nil {
		f = os.ReadFile
	}
	b, err := f(path)
	return string(b), err
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// ExecRun is the default Runner: it runs the command and returns stdout.
func ExecRun(ctx context.Context, name string, args ...string) ([]byte, error) {
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// Take reads the machine now (about a second: the CPU reading covers an interval).
func Take(ctx context.Context) (sched.Sample, error) { return TakeWith(ctx, Options{}) }

// TakeWith is Take with injectable inputs. It returns whatever it could read together with an error naming
// every part it could not, so a caller can use the partial sample (observe) or refuse (enforce); sched.Admission
// itself refuses a sample whose capacities are missing.
func TakeWith(ctx context.Context, o Options) (sched.Sample, error) {
	var s sched.Sample
	var errs []error
	s.At = o.now()
	var err error
	switch o.os() {
	case "darwin":
		err = o.takeDarwin(ctx, &s)
	case "linux":
		err = o.takeLinux(ctx, &s)
	default:
		err = fmt.Errorf("sampling is not supported on %s", o.os())
	}
	if err != nil {
		errs = append(errs, err)
	}
	if err := o.takeDocker(ctx, &s); err != nil {
		errs = append(errs, err)
	}
	return s, errors.Join(errs...)
}

func (o Options) takeDarwin(ctx context.Context, s *sched.Sample) error {
	out, err := o.run(ctx, "sysctl", "hw.ncpu", "hw.memsize", "vm.loadavg", "kern.memorystatus_vm_pressure_level")
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	sc, err := ParseSysctl(out)
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	s.HostCap = sched.Pool{CPU: float64(sc.NCPU), Mem: sc.MemSize}
	s.Load1, s.MemPressure = sc.Load1, sc.MemPressure

	out, err = o.run(ctx, "memory_pressure")
	if err != nil {
		return fmt.Errorf("host memory: %w", err)
	}
	mp, err := ParseMemoryPressure(out)
	if err != nil {
		return fmt.Errorf("host memory: %w", err)
	}
	s.Host.Mem = int64(float64(sc.MemSize) * float64(100-mp.FreePercent) / 100)
	s.SwapOutBytesPerSec = o.swapRate(mp.SwapOuts, mp.PageSize)

	out, err = o.run(ctx, "top", "-l", "2", "-s", "1", "-n", "0")
	if err != nil {
		return fmt.Errorf("host cpu: %w", err)
	}
	busy, err := ParseTopCPU(out)
	if err != nil {
		return fmt.Errorf("host cpu: %w", err)
	}
	s.Host.CPU = busy * float64(sc.NCPU)

	// The Docker VM's own footprint on the host, so host "other" does not count it twice.
	if out, err := o.run(ctx, "ps", "-axo", "pid,pcpu,pmem,rss,comm"); err == nil {
		s.VMHost.CPU, s.VMHost.Mem = ParsePS(out, "Virtualization.VirtualMachine", "com.docker.virtualization", "com.docker.hyperkit")
	}
	return nil
}

func (o Options) takeLinux(ctx context.Context, s *sched.Sample) error {
	stat1, err := o.read("/proc/stat")
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	b1, t1, err := ParseProcStat(stat1)
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	iv := o.Interval
	if iv <= 0 {
		iv = time.Second
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(iv):
	}
	stat2, err := o.read("/proc/stat")
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	b2, t2, err := ParseProcStat(stat2)
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	ncpu := float64(runtime.NumCPU())
	if t2 > t1 {
		s.Host.CPU = clamp01(float64(b2-b1)/float64(t2-t1)) * ncpu
	}
	s.HostCap.CPU = ncpu
	mem, err := o.read("/proc/meminfo")
	if err != nil {
		return fmt.Errorf("host memory: %w", err)
	}
	total, avail, err := ParseMeminfo(mem)
	if err != nil {
		return fmt.Errorf("host memory: %w", err)
	}
	s.HostCap.Mem, s.Host.Mem = total, total-avail
	if la, err := o.read("/proc/loadavg"); err == nil {
		s.Load1 = ParseLoadavg(la)
	}
	s.MemPressure = 1
	if vm, err := o.read("/proc/vmstat"); err == nil {
		if n, err := ParseVMStat(vm); err == nil {
			s.SwapOutBytesPerSec = o.swapRate(n, int64(os.Getpagesize()))
		}
	}
	return nil
}

func (o Options) takeDocker(ctx context.Context, s *sched.Sample) error {
	out, err := o.run(ctx, "docker", "info", "--format", "{{.NCPU}} {{.MemTotal}}")
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	info, err := ParseDockerInfo(out)
	if err != nil {
		return err
	}
	s.VMCap = sched.Pool{CPU: float64(info.CPUs), Mem: info.MemTot}
	stats, err := o.ContainerStats(ctx)
	if err != nil {
		return err
	}
	for _, c := range stats {
		s.VM.CPU += c.CPU
		s.VM.Mem += c.Mem
	}
	return nil
}

// RunStat is a container's use with the idem run it belongs to ("" for a container that is not idem's).
type RunStat struct {
	ContainerStat
	Run string
}

// ContainerStats reads every running container's use and the idem run label it carries.
func (o Options) ContainerStats(ctx context.Context) ([]RunStat, error) {
	out, err := o.run(ctx, "docker", "stats", "--no-stream", "--format", "{{json .}}")
	if err != nil {
		return nil, fmt.Errorf("docker stats: %w", err)
	}
	stats, err := ParseDockerStats(out)
	if err != nil {
		return nil, err
	}
	if len(stats) == 0 {
		return nil, nil
	}
	ps, err := o.run(ctx, "docker", "ps", "--format", `{{.ID}}\t{{.Label "`+docker.LabelRun+`"}}`)
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	runs := ParseDockerPS(ps)
	var res []RunStat
	for _, c := range stats {
		res = append(res, RunStat{ContainerStat: c, Run: runs[c.ID]})
	}
	return res, nil
}

// ByRun sums idem containers' use per run ID. Containers without a run label are not included.
func ByRun(stats []RunStat) map[string]sched.Pool {
	out := map[string]sched.Pool{}
	for _, c := range stats {
		if c.Run == "" {
			continue
		}
		p := out[c.Run]
		p.CPU += c.CPU
		p.Mem += c.Mem
		out[c.Run] = p
	}
	return out
}

// ContainerStats reads this machine's containers (Options{}).
func ContainerStats(ctx context.Context) ([]RunStat, error) { return Options{}.ContainerStats(ctx) }

type swapState struct {
	At       time.Time `json:"at"`
	SwapOuts int64     `json:"swapouts"`
	Rate     float64   `json:"rate"` // bytes/s measured when this baseline was taken
}

// swapRate is the swap-out rate since the previous reading kept in StateFile, and records this one. 0 when there
// is no previous reading or the counter went backwards (a reboot). Readings under a second apart return the last
// measured rate rather than 0: a zero would read as "no swap pressure" to admission.
func (o Options) swapRate(swapouts, pageSize int64) float64 {
	if o.StateFile == "" || pageSize <= 0 {
		return 0
	}
	now := o.now()
	var prev swapState
	if raw, err := o.read(o.StateFile); err == nil {
		_ = json.Unmarshal([]byte(raw), &prev)
	}
	dt := now.Sub(prev.At).Seconds()
	if prev.At.IsZero() || swapouts < prev.SwapOuts {
		o.saveSwap(swapState{At: now, SwapOuts: swapouts})
		return 0
	}
	// The baseline only advances once a second has passed, so interleaved readers never see a zero-length interval.
	if dt < 1 {
		return prev.Rate
	}
	rate := float64(swapouts-prev.SwapOuts) * float64(pageSize) / dt
	o.saveSwap(swapState{At: now, SwapOuts: swapouts, Rate: rate})
	return rate
}

// saveSwap replaces StateFile whole: a concurrent reader sees the old file or the new one, never a torn one.
func (o Options) saveSwap(st swapState) {
	dir := filepath.Dir(o.StateFile)
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	raw, _ := json.Marshal(st)
	tmp, err := os.CreateTemp(dir, ".samples-*")
	if err != nil {
		return
	}
	_ = tmp.Chmod(0o644)
	_, werr := tmp.Write(raw)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), o.StateFile) != nil {
		_ = os.Remove(tmp.Name())
	}
}
