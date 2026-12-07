package sched

import (
	"fmt"
	"time"
)

// QueuedPrefix starts the note of a light job that is not first in its lane.
const QueuedPrefix = "queued behind "

// Why kinds. A waiter's note repeats only when its kind or the holders change.
const (
	KindNoReading = "no-reading"
	KindPressure  = "pressure"
	KindSwap      = "swap"
	// KindCPU is a CPU refusal by GrantAdmission.
	//
	// Deprecated: removed in Task 6.
	KindCPU = "cpu"
	KindMem = "mem"
	// KindOtherCPU is a CPU refusal by GrantAdmission that other load alone causes.
	//
	// Deprecated: removed in Task 6.
	KindOtherCPU = "other-cpu"
	KindOtherMem = "other-mem"
	// KindQueued is a job that is not first in its lane. The store gives it; Admission never does.
	KindQueued = "queued"
	// KindOversized is a memory ask over the ceiling while a lease is held (for GrantAdmission, a native run's CPU
	// ask too).
	KindOversized = "oversized"
	// KindDrain is a lane's head held back while the other lane's head waits as oversized: that job runs only alone,
	// so nothing new starts until it has. The store gives it; Admission never does.
	KindDrain = "oversized-drain"
)

// tolerance absorbs float noise in comparisons: 10.2 − 7.95 is 2.2499999999999991, and that fits a 2.25 floor.
const tolerance = 1e-9

// Decision is the answer to "may this job start now".
type Decision struct {
	OK bool
	// Kind and Why say why the job waits. Both are empty when OK, except that Why explains an admission of a job
	// that exceeds the ceiling on its own.
	Kind, Why string
	// OtherCPU is the host's other CPU load in cores, for the start line and messages. It decides nothing.
	OtherCPU float64
	// OtherBelowMem says other memory alone leaves less than the job's memory ask under the ceiling in some pool, so
	// no idem job ending would let it in.
	OtherBelowMem bool
	// Quota is set when a heavy container job is admitted: its CPU quota (`--cpus`), HeavyQuota of the VM's CPUs.
	Quota float64
	// LegacyCPU is set when any heavy job is admitted: the cap, HeavyQuota of the VM's CPUs (the host's with no VM
	// reading). Its lease writes it as its weight, so an idem 0.3 counts a heavy job at the cap during its ramp, a
	// native one too.
	LegacyCPU float64

	// Grant is set by GrantAdmission when OK: the memory ask, and the CPU ask or less.
	//
	// Deprecated: removed in Task 6.
	Grant Pool
	// Floor and Fit are GrantAdmission's least CPU and the CPU headroom.
	//
	// Deprecated: removed in Task 6.
	Floor, Fit float64
	// OtherBelowFloor is GrantAdmission's OtherBelowMem, for CPU too.
	//
	// Deprecated: removed in Task 6.
	OtherBelowFloor bool
}

func (d Decision) wait(kind, why string) Decision {
	d.OK, d.Grant, d.Kind, d.Why = false, Pool{}, kind, why
	return d
}

func (d Decision) admit(grant Pool, why string) Decision {
	d.OK, d.Grant, d.Kind, d.Why = true, grant, "", why
	return d
}

// memPool is one pool's memory for an admission: what it carries, what is not idem's, and ceiling × capacity.
type memPool struct {
	name        string
	used, other int64
	lim         float64
}

// memPools are the pools a job at place loads, VM first, or a reason when a capacity reading is missing.
func memPools(s Sample, leases []Lease, place Place, ceiling float64, now time.Time) (ps []memPool, why string) {
	if s.HostCap.CPU <= 0 || s.HostCap.Mem <= 0 {
		return nil, "no capacity reading for the host"
	}
	if place == InVM && (s.VMCap.CPU <= 0 || s.VMCap.Mem <= 0) {
		return nil, "no capacity reading for the Docker VM"
	}
	host, vm := inUse(s, leases, now)
	hostOther, vmOther := Other(s, leases)
	if place == InVM {
		ps = append(ps, memPool{"vm", vm, vmOther.Mem, float64(s.VMCap.Mem) * ceiling / 100})
	}
	return append(ps, memPool{"host", host, hostOther.Mem, float64(s.HostCap.Mem) * ceiling / 100}), ""
}

// Admission says whether a job may start now (design §4.8.3). Its memory ask must fit under ceiling percent of
// every pool it loads (the Docker VM and the host for a container, the host for a native run or `idem lock`), all
// or nothing, with memory that is not idem's counted. Host memory pressure must be below critical and swap-out at
// most SwapBlockBytesPerSec. A heavy job also needs a free heavy slot: fewer than heavyWidth heavy leases held
// (below 1 reads as 1). A memory ask over the ceiling on its own is admitted only when no other lease is held. No
// CPU reading enters the decision; OtherCPU is set for the record only.
func Admission(s Sample, leases []Lease, memAsk int64, lane Lane, place Place, ceiling float64, heavyWidth int, now time.Time) Decision {
	hostOther, _ := Other(s, leases)
	d := Decision{OtherCPU: hostOther.CPU}
	ps, why := memPools(s, leases, place, ceiling, now)
	if why != "" {
		return d.wait(KindNoReading, why)
	}
	if s.MemPressure >= CriticalPressure {
		return d.wait(KindPressure, "host memory pressure is critical")
	}
	if s.SwapOutBytesPerSec > SwapBlockBytesPerSec {
		return d.wait(KindSwap, fmt.Sprintf("host swap-out is %.0f MiB/s", s.SwapOutBytesPerSec/(1<<20)))
	}
	if lane == Heavy {
		var held []Lease
		for _, l := range leases {
			if laneOf(l, laneCPUs(s)) == Heavy {
				held = append(held, l)
			}
		}
		if len(held) >= max(heavyWidth, 1) {
			return d.wait(KindLane, laneWhy(held, now))
		}
	}

	var oversized string
	for _, p := range ps {
		if float64(memAsk) > p.lim {
			oversized = fmt.Sprintf("%s mem: %s wanted is over the %.0f%% ceiling (%s)", p.name, fmtAmount(float64(memAsk), true), ceiling, fmtAmount(p.lim, true))
			break
		}
	}
	if oversized != "" {
		if len(leases) > 0 {
			return d.wait(KindOversized, oversized)
		}
		return d.admitted(lane, place, s, ceiling, "exceeds the ceiling on its own, admitted because no other lease is held ("+oversized+")")
	}

	// The first refusal by pool order, preferring one that other memory alone causes: that one no idem job's end
	// can clear.
	var kind, refusal string
	for _, p := range ps {
		if float64(p.used+memAsk) <= p.lim {
			continue
		}
		if p.lim-float64(p.other) < float64(memAsk) {
			if !d.OtherBelowMem {
				d.OtherBelowMem = true
				kind = KindOtherMem
				refusal = fmt.Sprintf("other load on the %s is %s, the ceiling %s; this job needs %s",
					p.name, fmtAmount(float64(p.other), true), fmtAmount(p.lim, true), fmtAmount(float64(memAsk), true))
			}
		} else if kind == "" {
			kind = KindMem
			refusal = fmt.Sprintf("%s mem: %s in use + %s wanted is over the %.0f%% ceiling (%s)",
				p.name, fmtAmount(float64(p.used), true), fmtAmount(float64(memAsk), true), ceiling, fmtAmount(p.lim, true))
		}
	}
	if kind != "" {
		return d.wait(kind, refusal)
	}
	return d.admitted(lane, place, s, ceiling, "")
}

// admitted admits a job: a heavy one with the cap for older readers, and a heavy container job with the CPU quota
// it runs under.
func (d Decision) admitted(lane Lane, place Place, s Sample, ceiling float64, why string) Decision {
	if lane == Heavy {
		d.LegacyCPU = HeavyQuota(laneCPUs(s), ceiling)
		if place == InVM {
			d.Quota = HeavyQuota(s.VMCap.CPU, ceiling)
		}
	}
	return d.admit(Pool{}, why)
}
