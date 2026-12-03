// Package sample reads the machine for the scheduler (design §4.8.2): what the host and the Docker VM have and
// how much of it is in use. The parsers are pure and tested against output captured on the owner's Mac
// (testdata/); Take runs the commands.
package sample

import (
	"bufio"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Sysctl is what `sysctl hw.ncpu hw.memsize vm.loadavg kern.memorystatus_vm_pressure_level` says.
type Sysctl struct {
	NCPU        int
	MemSize     int64
	Load1       float64
	MemPressure int // 1 normal, 2 warning, 4 critical
}

var loadavg = regexp.MustCompile(`vm\.loadavg:\s*\{\s*([0-9.]+)`)

// ParseSysctl reads `sysctl` output. Lines it does not know (an uptime line after it, say) are ignored.
func ParseSysctl(text string) (Sysctl, error) {
	var s Sysctl
	var haveCPU, haveMem bool
	for _, l := range lines(text) {
		switch {
		case strings.HasPrefix(l, "hw.ncpu:"):
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(l, "hw.ncpu:")))
			if err != nil || n <= 0 {
				return s, fmt.Errorf("sysctl hw.ncpu: %q", l)
			}
			s.NCPU, haveCPU = n, true
		case strings.HasPrefix(l, "hw.memsize:"):
			n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(l, "hw.memsize:")), 10, 64)
			if err != nil || n <= 0 {
				return s, fmt.Errorf("sysctl hw.memsize: %q", l)
			}
			s.MemSize, haveMem = n, true
		case strings.HasPrefix(l, "kern.memorystatus_vm_pressure_level:"):
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(l, "kern.memorystatus_vm_pressure_level:")))
			if err != nil {
				return s, fmt.Errorf("sysctl pressure level: %q", l)
			}
			s.MemPressure = n
		case strings.HasPrefix(l, "vm.loadavg:"):
			if m := loadavg.FindStringSubmatch(l); m != nil {
				s.Load1, _ = strconv.ParseFloat(m[1], 64)
			}
		}
	}
	if !haveCPU || !haveMem {
		return s, fmt.Errorf("sysctl output has no hw.ncpu/hw.memsize")
	}
	return s, nil
}

// MemoryPressure is what `memory_pressure` says about free memory and swap.
type MemoryPressure struct {
	FreePercent int   // "System-wide memory free percentage"
	SwapOuts    int64 // pages swapped out since boot
	PageSize    int64
}

var (
	pageSizeRe = regexp.MustCompile(`page size of (\d+)`)
	freePctRe  = regexp.MustCompile(`System-wide memory free percentage:\s*(\d+)%`)
	swapoutsRe = regexp.MustCompile(`(?m)^Swapouts:\s*(\d+)`)
)

// ParseMemoryPressure reads `memory_pressure` output.
func ParseMemoryPressure(text string) (MemoryPressure, error) {
	var m MemoryPressure
	pg := pageSizeRe.FindStringSubmatch(text)
	fr := freePctRe.FindStringSubmatch(text)
	if pg == nil || fr == nil {
		return m, fmt.Errorf("memory_pressure output has no page size or free percentage")
	}
	m.PageSize, _ = strconv.ParseInt(pg[1], 10, 64)
	m.FreePercent, _ = strconv.Atoi(fr[1])
	if so := swapoutsRe.FindStringSubmatch(text); so != nil {
		m.SwapOuts, _ = strconv.ParseInt(so[1], 10, 64)
	}
	return m, nil
}

var topCPU = regexp.MustCompile(`CPU usage:\s*([0-9.]+)% user,\s*([0-9.]+)% sys,\s*([0-9.]+)% idle`)

// ParseTopCPU returns the busy fraction (0..1) from the LAST "CPU usage" line: with `top -l 2 -s 1` the first
// sample is since boot, only the second covers an interval.
func ParseTopCPU(text string) (float64, error) {
	all := topCPU.FindAllStringSubmatch(text, -1)
	if len(all) == 0 {
		return 0, fmt.Errorf("top output has no CPU usage line")
	}
	idle, _ := strconv.ParseFloat(all[len(all)-1][3], 64)
	return clamp01((100 - idle) / 100), nil
}

// ParseProcStat reads the aggregate "cpu" line of /proc/stat: busy and total jiffies.
func ParseProcStat(text string) (busy, total uint64, err error) {
	for _, l := range lines(text) {
		f := strings.Fields(l)
		if len(f) < 5 || f[0] != "cpu" {
			continue
		}
		var v []uint64
		for _, s := range f[1:] {
			n, e := strconv.ParseUint(s, 10, 64)
			if e != nil {
				return 0, 0, fmt.Errorf("/proc/stat: %q", l)
			}
			v = append(v, n)
		}
		for i, n := range v {
			if i < 8 { // guest and guest_nice are already inside user and nice
				total += n
			}
		}
		idle := v[3]
		if len(v) > 4 {
			idle += v[4] // iowait is not busy
		}
		return total - idle, total, nil
	}
	return 0, 0, fmt.Errorf("/proc/stat has no cpu line")
}

// ParseMeminfo returns MemTotal and MemAvailable in bytes from /proc/meminfo.
func ParseMeminfo(text string) (total, avail int64, err error) {
	for _, l := range lines(text) {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		n, e := strconv.ParseInt(f[1], 10, 64)
		if e != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = n * 1024
		case "MemAvailable:":
			avail = n * 1024
		}
	}
	if total <= 0 || avail <= 0 {
		return 0, 0, fmt.Errorf("/proc/meminfo has no MemTotal/MemAvailable")
	}
	return total, avail, nil
}

// ParseVMStat returns pswpout (pages swapped out since boot) from /proc/vmstat.
func ParseVMStat(text string) (int64, error) {
	for _, l := range lines(text) {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "pswpout" {
			return strconv.ParseInt(f[1], 10, 64)
		}
	}
	return 0, fmt.Errorf("/proc/vmstat has no pswpout")
}

// ParseLoadavg returns the 1-minute load from /proc/loadavg.
func ParseLoadavg(text string) float64 {
	f := strings.Fields(text)
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

// DockerInfo is the Docker VM's allocation, from `docker info --format '{{.NCPU}} {{.MemTotal}} ...'`.
type DockerInfo struct {
	CPUs   int
	MemTot int64
}

// ParseDockerInfo reads the first two fields: CPUs and total memory in bytes.
func ParseDockerInfo(text string) (DockerInfo, error) {
	f := strings.Fields(text)
	if len(f) < 2 {
		return DockerInfo{}, fmt.Errorf("docker info: %q", strings.TrimSpace(text))
	}
	c, e1 := strconv.Atoi(f[0])
	m, e2 := strconv.ParseInt(f[1], 10, 64)
	if e1 != nil || e2 != nil || c <= 0 || m <= 0 {
		return DockerInfo{}, fmt.Errorf("docker info: %q", strings.TrimSpace(text))
	}
	return DockerInfo{CPUs: c, MemTot: m}, nil
}

// ContainerStat is one container's use: cores (docker's 100% is one core) and bytes.
type ContainerStat struct {
	ID, Name string
	CPU      float64
	Mem      int64
}

// ParseDockerStats reads `docker stats --no-stream --format '{{json .}}'`, one JSON object per line.
func ParseDockerStats(text string) ([]ContainerStat, error) {
	var out []ContainerStat
	for _, l := range lines(text) {
		var r struct {
			ID, Name, CPUPerc, MemUsage string
		}
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			return nil, fmt.Errorf("docker stats: %w", err)
		}
		if strings.TrimSpace(r.CPUPerc) == "--" || strings.HasPrefix(strings.TrimSpace(r.MemUsage), "--") {
			continue // a paused or restarting container has no reading
		}
		cpu, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(r.CPUPerc), "%"), 64)
		if err != nil {
			return nil, fmt.Errorf("docker stats cpu %q", r.CPUPerc)
		}
		used, _, _ := strings.Cut(r.MemUsage, "/")
		mem, err := ParseBytes(used)
		if err != nil {
			return nil, fmt.Errorf("docker stats mem %q: %w", r.MemUsage, err)
		}
		out = append(out, ContainerStat{ID: r.ID, Name: r.Name, CPU: cpu / 100, Mem: mem})
	}
	return out, nil
}

var byteRe = regexp.MustCompile(`^\s*([0-9]*\.?[0-9]+)\s*([A-Za-z]*)\s*$`)

var byteUnits = map[string]float64{
	"": 1, "b": 1,
	"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40,
}

// ParseBytes reads docker's "8.146GiB", "512MB", "0B".
func ParseBytes(s string) (int64, error) {
	m := byteRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("not a size: %q", s)
	}
	mult, ok := byteUnits[strings.ToLower(m[2])]
	if !ok {
		return 0, fmt.Errorf("unknown unit in %q", s)
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	return int64(v*mult + 0.5), nil
}

// ParseDockerPS reads `docker ps --format '{{.ID}}\t{{.Label "idem.run"}}'` into container ID → run ID. A
// container without the label (not idem's) maps to "".
func ParseDockerPS(text string) map[string]string {
	out := map[string]string{}
	for _, l := range lines(text) {
		id, run, _ := strings.Cut(l, "\t")
		if id != "" {
			out[strings.TrimSpace(id)] = strings.TrimSpace(run)
		}
	}
	return out
}

// ParsePS reads `ps -axo pid,pcpu,pmem,rss,comm` and returns the summed use of processes whose command contains
// any of match: cores (ps's 100 is one core) and resident bytes. The Docker VM's host footprint comes from here.
func ParsePS(text string, match ...string) (cpu float64, mem int64) {
	for _, l := range lines(text) {
		f := strings.Fields(l)
		if len(f) < 5 {
			continue
		}
		if _, err := strconv.Atoi(f[0]); err != nil {
			continue // the header
		}
		comm := strings.Join(f[4:], " ")
		hit := false
		for _, m := range match {
			if strings.Contains(comm, m) {
				hit = true
			}
		}
		if !hit {
			continue
		}
		c, e1 := strconv.ParseFloat(f[1], 64)
		r, e2 := strconv.ParseInt(f[3], 10, 64)
		if e1 != nil || e2 != nil {
			continue
		}
		cpu += c / 100
		mem += r * 1024
	}
	return cpu, mem
}

func lines(text string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if l := strings.TrimRight(sc.Text(), "\r"); strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
