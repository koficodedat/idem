package load

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/sched"
)

// SnapshotVersion is the JSON schema version of Snapshot. Fields are only added within a version.
const SnapshotVersion = 1

// Snapshot is the live view `idem load` prints (design §4.8.9): each pool's capacity and what is in use, split
// into idem's share and everything else, the ceiling, the leases and the queue.
type Snapshot struct {
	Version int       `json:"version"`
	At      time.Time `json:"at"`
	Mode    string    `json:"mode"`
	Ceiling float64   `json:"ceilingPercent"`
	Host    PoolView  `json:"host"`
	VM      PoolView  `json:"vm"`
	Load1   float64   `json:"load1"`
	// MemPressure is the kernel's level (1 normal, 2 warning, 4 critical); SwapOutMiBPerSec the swap-out rate.
	MemPressure      int            `json:"memPressure"`
	SwapOutMiBPerSec float64        `json:"swapOutMiBPerSec"`
	Leases           []LeaseView    `json:"leases"`
	Queue            []WaiterView   `json:"queue"`
	Problems         []string       `json:"problems,omitempty"` // readings that failed
	Extra            map[string]any `json:"extra,omitempty"`
}

// PoolView is one pool: capacity, use, idem's share and the rest.
type PoolView struct {
	CapCPU   float64 `json:"capCpu"`
	CapMem   int64   `json:"capMem"`
	UsedCPU  float64 `json:"usedCpu"`
	UsedMem  int64   `json:"usedMem"`
	IdemCPU  float64 `json:"idemCpu"`
	IdemMem  int64   `json:"idemMem"`
	OtherCPU float64 `json:"otherCpu"`
	OtherMem int64   `json:"otherMem"`
}

// LeaseView is a running job.
type LeaseView struct {
	Repo  string    `json:"repo"`
	Sha   string    `json:"sha,omitempty"`
	Job   string    `json:"job,omitempty"`
	Place string    `json:"place"` // vm | host
	Since time.Time `json:"since"`
	// WeightCPU and WeightMem are the grant, as they were before grants; AskCPU and GrantCPU say it outright.
	WeightCPU float64 `json:"weightCpu"`
	WeightMem int64   `json:"weightMem"`
	AskCPU    float64 `json:"askCpu"`
	GrantCPU  float64 `json:"grantCpu"`
	UseCPU    float64 `json:"useCpu"`
	UseMem    int64   `json:"useMem"`
}

// WaiterView is a queued run.
type WaiterView struct {
	Position int       `json:"position"`
	Repo     string    `json:"repo"`
	Sha      string    `json:"sha,omitempty"`
	Job      string    `json:"job,omitempty"`
	Since    time.Time `json:"since"`
	// AskCPU is the CPU the job asks for, FloorCPU the least it may start with and Why what it waits for.
	AskCPU   float64 `json:"askCpu,omitempty"`
	FloorCPU float64 `json:"floorCpu,omitempty"`
	Why      string  `json:"why,omitempty"`
}

// NewSnapshot assembles the view from a sample, the leases and the queue. ceiling is a percent.
func NewSnapshot(mode string, ceiling float64, sm sched.Sample, leases []sched.Lease, waiting []sched.Waiter, problems []string, now time.Time) Snapshot {
	s := Snapshot{Version: SnapshotVersion, At: now, Mode: mode, Ceiling: ceiling, Load1: sm.Load1, MemPressure: sm.MemPressure,
		SwapOutMiBPerSec: sm.SwapOutBytesPerSec / (1 << 20), Leases: []LeaseView{}, Queue: []WaiterView{}, Problems: problems}
	hostO, vmO := sched.Other(sm, leases)
	s.Host = PoolView{CapCPU: sm.HostCap.CPU, CapMem: sm.HostCap.Mem, UsedCPU: sm.Host.CPU, UsedMem: sm.Host.Mem, OtherCPU: hostO.CPU, OtherMem: hostO.Mem}
	s.Host.IdemCPU, s.Host.IdemMem = nonneg(sm.Host.CPU-hostO.CPU), nonnegI(sm.Host.Mem-hostO.Mem)
	s.VM = PoolView{CapCPU: sm.VMCap.CPU, CapMem: sm.VMCap.Mem, UsedCPU: sm.VM.CPU, UsedMem: sm.VM.Mem, OtherCPU: vmO.CPU, OtherMem: vmO.Mem}
	s.VM.IdemCPU, s.VM.IdemMem = nonneg(sm.VM.CPU-vmO.CPU), nonnegI(sm.VM.Mem-vmO.Mem)
	for _, l := range leases {
		place := "vm"
		if l.Place == sched.OnHost {
			place = "host"
		}
		s.Leases = append(s.Leases, LeaseView{Repo: l.Repo, Sha: l.Sha, Job: l.Job, Place: place, Since: l.Admitted,
			WeightCPU: l.Grant.CPU, WeightMem: l.Grant.Mem, AskCPU: l.Ask.CPU, GrantCPU: l.Grant.CPU, UseCPU: l.Measured.CPU, UseMem: l.Measured.Mem})
	}
	sort.SliceStable(waiting, func(i, j int) bool { return waiting[i].Seq < waiting[j].Seq })
	for i, w := range waiting {
		s.Queue = append(s.Queue, WaiterView{Position: i + 1, Repo: w.Repo, Sha: w.Sha, Job: w.Job, Since: w.Since, AskCPU: w.AskCPU, FloorCPU: cappedFloor(w, sm, ceiling), Why: w.Why})
	}
	return s
}

// cappedFloor is a waiter's floor, never above the ceiling of the smaller pool a container job loads (design
// §4.8.3). A ticket behind another waiter still has the floor it was taken with, before any capacity was read. A
// native run or `idem lock` needs its whole ask.
func cappedFloor(w sched.Waiter, sm sched.Sample, ceiling float64) float64 {
	if w.Place != sched.InVM || sm.HostCap.CPU <= 0 {
		return w.Floor
	}
	limit := sm.HostCap.CPU
	if sm.VMCap.CPU > 0 {
		limit = math.Min(limit, sm.VMCap.CPU)
	}
	return math.Min(w.Floor, limit*ceiling/100)
}

func nonneg(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

func nonnegI(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

// Text is the human view.
func (s Snapshot) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "idem load · scheduler %s · ceiling %.0f%% of each pool\n\n", s.Mode, s.Ceiling)
	fmt.Fprintf(&b, "%-10s %18s %18s %18s %18s\n", "", "capacity", "in use", "idem", "other")
	row := func(name string, p PoolView) {
		if p.CapCPU == 0 && p.CapMem == 0 {
			fmt.Fprintf(&b, "%-10s %s\n", name, "(no reading)")
			return
		}
		cell := func(cpu float64, mem int64) string { return fmt.Sprintf("%.1f cpu %s", cpu, fmtGiB(mem)) }
		fmt.Fprintf(&b, "%-10s %18s %18s %18s %18s\n", name, cell(p.CapCPU, p.CapMem), cell(p.UsedCPU, p.UsedMem), cell(p.IdemCPU, p.IdemMem), cell(p.OtherCPU, p.OtherMem))
	}
	row("host", s.Host)
	row("docker vm", s.VM)
	fmt.Fprintf(&b, "\nload %.2f · memory pressure %d · swap-out %.1f MiB/s\n", s.Load1, s.MemPressure, s.SwapOutMiBPerSec)
	b.WriteString("\nrunning\n")
	if len(s.Leases) == 0 {
		b.WriteString("  nothing from idem\n")
	}
	for _, l := range s.Leases {
		held := fmt.Sprintf("weight %.1f cpu %s", l.GrantCPU, fmtGiB(l.WeightMem))
		if l.GrantCPU < l.AskCPU-1e-9 {
			held = fmt.Sprintf("%.1f of %.1f cores %s", l.GrantCPU, l.AskCPU, fmtGiB(l.WeightMem))
		}
		fmt.Fprintf(&b, "  %-10s %-8s %-12s %-5s %s · using %.1f cpu %s · %s\n", l.Repo, short(l.Sha), l.Job, l.Place,
			held, l.UseCPU, fmtGiB(l.UseMem), age(s.At.Sub(l.Since)))
	}
	b.WriteString("\nqueue\n")
	if len(s.Queue) == 0 {
		b.WriteString("  empty\n")
	}
	for _, w := range s.Queue {
		fmt.Fprintf(&b, "  %d. %s @ %s, waiting %s%s\n", w.Position, w.Repo, short(w.Sha), age(s.At.Sub(w.Since)), w.needs())
	}
	for _, p := range s.Problems {
		fmt.Fprintf(&b, "\nnote: %s\n", p)
	}
	return b.String()
}

func fmtGiB(n int64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func age(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}

// needs is what a queued job needs, for the queue row: its floor and ask, or its whole ask when the floor is the ask.
func (w WaiterView) needs() string {
	switch {
	case w.AskCPU <= 0:
		return ""
	case w.FloorCPU >= w.AskCPU-1e-9:
		return fmt.Sprintf(", needs %.1f", w.AskCPU)
	default:
		return fmt.Sprintf(", needs at least %s (asks %.1f)", sched.ShowFloor(w.FloorCPU, 0), w.AskCPU)
	}
}
