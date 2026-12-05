package sched

import (
	"fmt"
	"math"
	"strconv"
	"time"
)

// The CPU floor (design §4.8.3): a container job is admitted with less CPU than it asks for, but not less than this.
const (
	// FloorShare is the part of the CPU ask a job must get at least.
	FloorShare = 0.25 // Proposed (design §4.8.3)
	// FloorMinCPU is the floor in cores for any ask above it.
	FloorMinCPU = 2.0 // Proposed (design §4.8.3)
	// GrantStep is what a reduced CPU grant is rounded down to (design §4.8.3).
	GrantStep = 0.1
)

// QueuedPrefix starts the note of a job that is not first in the queue.
const QueuedPrefix = "queued behind "

// Why kinds. A waiter's note repeats only when its kind or the holders change.
const (
	KindNoReading = "no-reading"
	KindPressure  = "pressure"
	KindSwap      = "swap"
	KindCPU       = "cpu"
	KindMem       = "mem"
	KindOtherCPU  = "other-cpu"
	KindOtherMem  = "other-mem"
	// KindQueued is a job that is not first in line. The store gives it; Admission never does.
	KindQueued = "queued"
	// KindOversized is a memory ask (or, for a native run or `idem lock`, a CPU or memory ask) over the ceiling
	// while a lease is held.
	KindOversized = "oversized"
)

// tolerance absorbs float noise in comparisons: 10.2 − 7.95 is 2.2499999999999991, and that fits a 2.25 floor.
const tolerance = 1e-9

// Decision is the answer to "may this job start now, and with how much".
type Decision struct {
	OK bool
	// Grant is set when OK. Its memory is the memory ask. Its CPU is the CPU ask when that fits, otherwise
	// between Floor and Fit.
	Grant Pool
	// Floor is the least CPU the job may start with. Fit is min(ask, CPU headroom of each pool it loads),
	// unrounded. For a native run or `idem lock` the floor is the whole ask.
	Floor, Fit float64
	// OtherCPU is the host's other load in cores, for the start line and messages.
	OtherCPU float64
	// OtherBelowFloor says other load alone leaves less than the floor (CPU) or the ask (memory) under the ceiling
	// in some pool, so no idem job ending would let this one in.
	OtherBelowFloor bool
	// Kind and Why say why the job waits. Both are empty when OK, except that Why explains an admission of a job
	// that exceeds the ceiling on its own.
	Kind, Why string
}

// Floor is a CPU ask's floor: max(FloorShare × ask, FloorMinCPU), never more than the ask, and never more than
// poolCeilingCPU, the ceiling of the smaller pool the job loads. poolCeilingCPU <= 0 means no cap.
func Floor(askCPU, poolCeilingCPU float64) float64 {
	f := math.Min(math.Max(FloorShare*askCPU, FloorMinCPU), askCPU)
	if poolCeilingCPU > 0 {
		f = math.Min(f, poolCeilingCPU)
	}
	return f
}

// pool is one pool's figures for an admission.
type pool struct {
	name           string
	used, other    Pool
	limCPU, limMem float64 // ceiling × capacity
}

func (p pool) headCPU() float64 { return p.limCPU - p.used.CPU }

// pools are the pools a job at place loads, VM first, with what each carries and its limits, or a
// reason when a capacity reading is missing.
func pools(s Sample, leases []Lease, place Place, ceiling float64, now time.Time) (ps []pool, why string) {
	if s.HostCap.CPU <= 0 || s.HostCap.Mem <= 0 {
		return nil, "no capacity reading for the host"
	}
	if place == InVM && (s.VMCap.CPU <= 0 || s.VMCap.Mem <= 0) {
		return nil, "no capacity reading for the Docker VM"
	}
	host, vm := inUse(s, leases, now)
	hostOther, vmOther := Other(s, leases)
	mk := func(name string, used, other, capacity Pool) pool {
		return pool{name, used, other, capacity.CPU * ceiling / 100, float64(capacity.Mem) * ceiling / 100}
	}
	if place == InVM {
		ps = append(ps, mk("vm", vm, vmOther, s.VMCap))
	}
	return append(ps, mk("host", host, hostOther, s.HostCap)), ""
}

// FreeCPU is the smallest CPU headroom under the ceiling of the pools a job at place loads, never below zero.
func FreeCPU(s Sample, leases []Lease, place Place, ceiling float64, now time.Time) float64 {
	ps, why := pools(s, leases, place, ceiling, now)
	if why != "" {
		return 0
	}
	free := math.Inf(1)
	for _, p := range ps {
		free = math.Min(free, p.headCPU())
	}
	return math.Max(free, 0)
}

// Admission says whether a job asking for ask may start now at ceiling percent of each pool it loads, and with
// what grant (design §4.8.3). A container job's memory is all or nothing; its CPU may be reduced to what fits, down
// to its floor. A native run or `idem lock` (OnHost) gets no grant: CPU and memory are all or nothing on the host
// pool, and an ask over the ceiling on its own is admitted only when no lease is held (§4.8.7).
func Admission(s Sample, leases []Lease, ask Pool, place Place, ceiling float64, now time.Time) Decision {
	hostOther, _ := Other(s, leases)
	d := Decision{OtherCPU: hostOther.CPU}
	ps, why := pools(s, leases, place, ceiling, now)
	if why != "" {
		return d.wait(KindNoReading, why)
	}
	if s.MemPressure >= CriticalPressure {
		return d.wait(KindPressure, "host memory pressure is critical")
	}
	if s.SwapOutBytesPerSec > SwapBlockBytesPerSec {
		return d.wait(KindSwap, fmt.Sprintf("host swap-out is %.0f MiB/s", s.SwapOutBytesPerSec/(1<<20)))
	}

	whole := place == OnHost
	smallest := math.Inf(1)
	d.Fit = ask.CPU
	for _, p := range ps {
		smallest = math.Min(smallest, p.limCPU)
		d.Fit = math.Min(d.Fit, p.headCPU())
	}
	d.Fit = math.Max(d.Fit, 0)
	d.Floor = Floor(ask.CPU, smallest)
	if whole {
		d.Floor = ask.CPU
	}

	// An ask over the ceiling on its own: memory for any job, CPU too for a job that gets no grant.
	var oversized string
	for _, p := range ps {
		if oversized != "" {
			break
		}
		if whole && ask.CPU > p.limCPU {
			oversized = fmt.Sprintf("%s cpu: %s wanted is over the %.0f%% ceiling (%s)", p.name, fmtAmount(ask.CPU, false), ceiling, fmtAmount(p.limCPU, false))
		} else if float64(ask.Mem) > p.limMem {
			oversized = fmt.Sprintf("%s mem: %s wanted is over the %.0f%% ceiling (%s)", p.name, fmtAmount(float64(ask.Mem), true), ceiling, fmtAmount(p.limMem, true))
		}
	}
	if oversized != "" {
		if len(leases) > 0 {
			return d.wait(KindOversized, oversized)
		}
		if whole {
			return d.admit(ask, "exceeds the ceiling on its own, admitted because no other lease is held ("+oversized+")")
		}
	}

	// The first refusal by pool order, preferring one that other load alone causes: that one no idem job's end
	// can clear.
	var kind, refusal string
	for _, p := range ps {
		if p.headCPU() < d.Floor-tolerance {
			if p.limCPU-p.other.CPU < d.Floor-tolerance {
				if !d.OtherBelowFloor {
					d.OtherBelowFloor = true
					kind = KindOtherCPU
					refusal = fmt.Sprintf("other load on the %s is %.1f cores, the ceiling %s; this job needs %s",
						p.name, p.other.CPU, showCeiling(p.limCPU, d.Floor), needs(whole, d.Floor, ask.CPU, p.limCPU))
				}
			} else if kind == "" {
				kind = KindCPU
				refusal = fmt.Sprintf("%s cpu: %.1f cores free, needs %s",
					p.name, stepDown(math.Max(p.headCPU(), 0)), needs(whole, d.Floor, ask.CPU, 0))
			}
		}
		if oversized != "" { // memory over the ceiling, alone: its memory is not checked
			continue
		}
		if float64(p.used.Mem+ask.Mem) > p.limMem {
			if p.limMem-float64(p.other.Mem) < float64(ask.Mem) {
				if !d.OtherBelowFloor {
					d.OtherBelowFloor = true
					kind = KindOtherMem
					refusal = fmt.Sprintf("other load on the %s is %s, the ceiling %s; this job needs %s",
						p.name, fmtAmount(float64(p.other.Mem), true), fmtAmount(p.limMem, true), fmtAmount(float64(ask.Mem), true))
				}
			} else if kind == "" {
				kind = KindMem
				refusal = fmt.Sprintf("%s mem: %s in use + %s wanted is over the %.0f%% ceiling (%s)",
					p.name, fmtAmount(float64(p.used.Mem), true), fmtAmount(float64(ask.Mem), true), ceiling, fmtAmount(p.limMem, true))
			}
		}
	}
	if kind != "" {
		return d.wait(kind, refusal)
	}

	g := Pool{CPU: grantCPU(ask.CPU, d.Fit, d.Floor), Mem: ask.Mem}
	if oversized != "" {
		return d.admit(g, "exceeds the ceiling on its own, admitted because no other lease is held ("+oversized+")")
	}
	return d.admit(g, "")
}

func (d Decision) wait(kind, why string) Decision {
	d.OK, d.Grant, d.Kind, d.Why = false, Pool{}, kind, why
	return d
}

func (d Decision) admit(grant Pool, why string) Decision {
	d.OK, d.Grant, d.Kind, d.Why = true, grant, "", why
	return d
}

// grantCPU is the CPU grant for an admitted job: the ask when it fits, otherwise fit rounded down to GrantStep and
// raised to the floor. It is never above the ask.
func grantCPU(ask, fit, floor float64) float64 {
	if fit >= ask-tolerance {
		return ask
	}
	return math.Min(math.Max(stepDown(fit), floor), ask)
}

// stepDown is v rounded down to a whole number of GrantSteps. v is first rounded to a millionth of a core, so float
// noise does not cost a step: 10.2 − 1.9 is 8.299999999999999 and gives 8.3, not 8.2.
func stepDown(v float64) float64 {
	per := math.Round(1 / GrantStep)
	micro := math.Round(v * 1e6)
	return math.Floor(micro/math.Round(1e6/per)) / per
}

// needs says what a job needs: its whole ask when it gets no grant, otherwise "at least" its floor and the ask.
// ceiling is the pool's CPU ceiling, or 0; a floor printed next to a ceiling never exceeds it.
func needs(whole bool, floor, ask, ceiling float64) string {
	if whole {
		return fmt.Sprintf("%.1f", ask)
	}
	return fmt.Sprintf("at least %s (asks %.1f)", ShowFloor(floor, ceiling), ask)
}

// showCeiling prints a pool's ceiling in cores: one decimal, or two when the floor shown next to it would
// otherwise round above it.
func showCeiling(ceiling, floor float64) string {
	if ceilStep(floor) > printed(ceiling)+tolerance {
		return fmt.Sprintf("%.2f", ceiling)
	}
	return fmt.Sprintf("%.1f", ceiling)
}

// printed is v as "%.1f" prints it.
func printed(v float64) float64 {
	p, _ := strconv.ParseFloat(fmt.Sprintf("%.1f", v), 64)
	return p
}

// ceilStep is v rounded up to GrantStep.
func ceilStep(v float64) float64 {
	per := math.Round(1 / GrantStep)
	return math.Ceil(v*per-tolerance) / per
}

// ShowFloor prints a floor rounded up to GrantStep, so a message never shows less than the real floor: a 2.25
// floor shows as "2.3". When that would exceed the pool's ceiling (a tiny VM: the floor is capped by the
// ceiling), it prints two decimals, as showCeiling does for the ceiling. ceiling <= 0 means none.
func ShowFloor(f, ceiling float64) string {
	if ceiling > 0 && ceilStep(f) > printed(ceiling)+tolerance {
		return fmt.Sprintf("%.2f", f)
	}
	return fmt.Sprintf("%.1f", ceilStep(f))
}
