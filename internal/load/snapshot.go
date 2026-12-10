package load

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/sched"
)

// SnapshotVersion is the JSON schema version of Snapshot. Fields are only added within a version. Version 2 (0.4)
// drops the CPU ask, grant and floor of 0.3.
const SnapshotVersion = 2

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
	Repo  string `json:"repo"`
	Sha   string `json:"sha,omitempty"`
	Job   string `json:"job,omitempty"`
	Place string `json:"place"` // vm | host
	// Lane is heavy or light; a lease from before 0.4 has none recorded and is read from its CPU figures.
	Lane  string    `json:"lane"`
	Since time.Time `json:"since"`
	// QuotaCPU is a heavy container's CPU quota in cores; 0 for none.
	QuotaCPU float64 `json:"quotaCpu"`
	// WeightCPU and WeightMem are the lease's weight: for a heavy lease the cap, else 1 core, and its memory ask. A
	// lease from before 0.4 gives its grant.
	WeightCPU float64 `json:"weightCpu"`
	WeightMem int64   `json:"weightMem"`
	UseCPU    float64 `json:"useCpu"`
	UseMem    int64   `json:"useMem"`
}

// WaiterView is a queued run.
type WaiterView struct {
	Position int `json:"position"` // in the whole queue, both lanes
	// Lane is heavy or light and LanePosition the place in that lane's FIFO. QuotaCPU is the quota a heavy
	// container job will get, 0 for none or unknown.
	Lane         string    `json:"lane"`
	LanePosition int       `json:"lanePosition"`
	QuotaCPU     float64   `json:"quotaCpu"`
	Repo         string    `json:"repo"`
	Sha          string    `json:"sha,omitempty"`
	Job          string    `json:"job,omitempty"`
	Since        time.Time `json:"since"`
	// Why is what the job waits for.
	Why string `json:"why,omitempty"`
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
			Lane: string(sched.LaneOf(l, sm)), QuotaCPU: l.Quota,
			WeightCPU: l.Grant.CPU, WeightMem: l.Grant.Mem, UseCPU: l.Measured.CPU, UseMem: l.Measured.Mem})
	}
	sort.SliceStable(waiting, func(i, j int) bool { return waiting[i].Seq < waiting[j].Seq })
	lanePos := LanePositions(waiting)
	for i, w := range waiting {
		var quota float64
		if w.Lane == sched.Heavy && w.Place == sched.InVM && sm.VMCap.CPU > 0 {
			quota = sched.HeavyQuota(sm.VMCap.CPU, ceiling)
		}
		s.Queue = append(s.Queue, WaiterView{Position: i + 1, Lane: string(w.Lane), LanePosition: lanePos[i], QuotaCPU: quota, Repo: w.Repo, Sha: w.Sha, Job: w.Job, Since: w.Since, Why: w.Why})
	}
	return s
}

// LanePositions is each waiter's place in its own lane's FIFO, for waiters in ticket order.
func LanePositions(waiting []sched.Waiter) []int {
	n := map[sched.Lane]int{}
	out := make([]int, len(waiting))
	for i, w := range waiting {
		n[w.Lane]++
		out[i] = n[w.Lane]
	}
	return out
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
		held := fmt.Sprintf("weight %.1f cpu %s", l.WeightCPU, fmtGiB(l.WeightMem))
		if l.QuotaCPU > 0 {
			held = fmt.Sprintf("%.1f cpu quota %s", l.QuotaCPU, fmtGiB(l.WeightMem))
		}
		fmt.Fprintf(&b, "  %-6s %-10s %-8s %-12s %-5s %s · using %.1f cpu %s · %s\n", laneName(l.Lane), l.Repo, short(l.Sha), l.Job, l.Place,
			held, l.UseCPU, fmtGiB(l.UseMem), age(s.At.Sub(l.Since)))
	}
	if h := s.heavyHolders(); len(h) > 0 {
		fmt.Fprintf(&b, "  heavy slot held by %s\n", strings.Join(h, ", "))
	}
	if h := s.StuckHolders(); len(h) > 0 {
		fmt.Fprintf(&b, "  held over 12h: %s (idem keeps a live holder's place however long it holds; if one is stuck, stop it yourself)\n", strings.Join(h, ", "))
	}
	b.WriteString("\nqueue\n")
	if len(s.Queue) == 0 {
		b.WriteString("  empty\n")
	}
	heavy := 0
	for _, w := range s.Queue {
		if w.Lane == string(sched.Heavy) {
			heavy++
		}
	}
	if heavy == 0 { // no heavy waiter: one list, as before 0.4
		for _, w := range s.Queue {
			s.queueRow(&b, w, w.Position)
		}
	} else {
		for _, lane := range []string{"heavy", "light"} {
			var in []WaiterView
			for _, w := range s.Queue {
				if laneName(w.Lane) == lane {
					in = append(in, w)
				}
			}
			if len(in) == 0 {
				continue
			}
			fmt.Fprintf(&b, "  %s lane: %d waiting\n", lane, len(in))
			for _, w := range in {
				s.queueRow(&b, w, w.LanePosition)
			}
		}
	}
	for _, p := range s.Problems {
		fmt.Fprintf(&b, "\nnote: %s\n", p)
	}
	return b.String()
}

// laneName is a lane as the view names it: a record with none is light.
func laneName(l string) string {
	if l == string(sched.Heavy) {
		return "heavy"
	}
	return "light"
}

// heavyHolders names the jobs that hold the heavy slot, oldest first, with how long each has run.
func (s Snapshot) heavyHolders() []string {
	var held []LeaseView
	for _, l := range s.Leases {
		if l.Lane == string(sched.Heavy) {
			held = append(held, l)
		}
	}
	sort.SliceStable(held, func(i, j int) bool { return held[i].Since.Before(held[j].Since) })
	var out []string
	for _, l := range held {
		n := l.Repo
		if l.Job != "" {
			n += " " + l.Job
		}
		if l.Sha != "" {
			n += " @ " + short(l.Sha)
		}
		if d := age(s.At.Sub(l.Since)); d != "0s" {
			n += " (" + d + ")"
		}
		out = append(out, n)
	}
	return out
}

// StuckAfter is how long a running job or a waiter may hold its place before the view names it. idem never frees a
// live holder (a stopped process is the owner's to resolve), so naming it is all idem does.
const StuckAfter = 12 * time.Hour

// StuckHolders names the running jobs and the waiters that have held their place for over StuckAfter, oldest first.
func (s Snapshot) StuckHolders() []string {
	type old struct {
		name  string
		since time.Time
	}
	var olds []old
	name := func(repo, job, sha string, since time.Time) string {
		n := repo
		if job != "" {
			n += " " + job
		}
		if sha != "" {
			n += " @ " + short(sha)
		}
		return n + " (" + age(s.At.Sub(since)) + ")"
	}
	for _, l := range s.Leases {
		if s.At.Sub(l.Since) > StuckAfter {
			olds = append(olds, old{name(l.Repo, l.Job, l.Sha, l.Since), l.Since})
		}
	}
	for _, w := range s.Queue {
		if s.At.Sub(w.Since) > StuckAfter {
			olds = append(olds, old{name(w.Repo, w.Job, w.Sha, w.Since), w.Since})
		}
	}
	sort.SliceStable(olds, func(i, j int) bool { return olds[i].since.Before(olds[j].since) })
	out := make([]string, len(olds))
	for i, o := range olds {
		out[i] = o.name
	}
	return out
}

// queueRow is one waiter: its place, and on the next line what it waits for.
func (s Snapshot) queueRow(b *strings.Builder, w WaiterView, pos int) {
	fmt.Fprintf(b, "  %d. %s%s @ %s, waiting %s\n", pos, w.Repo, jobSuffix(w.Job), short(w.Sha), age(s.At.Sub(w.Since)))
	if w.Why != "" {
		fmt.Fprintf(b, "     %s\n", w.Why)
	}
}

func jobSuffix(job string) string {
	if job == "" {
		return ""
	}
	return " " + job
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
