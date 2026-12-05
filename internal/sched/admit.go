package sched

import (
	"fmt"
	"time"
)

// Proposed constants (design §4.8.3, §4.8.10): set from the first week of observe data.
const (
	// RampWindow is how long a new lease counts at its weight when it measures less: its load has not shown yet.
	RampWindow = 30 * time.Second
	// CriticalPressure is the kernel memory-pressure level that blocks admission. Level 2 (warning) does not: an
	// idle Mac that has run for days sits there.
	CriticalPressure = 4
	// SwapBlockBytesPerSec is the swap-out rate above which the host is thrashing and nothing is admitted.
	SwapBlockBytesPerSec = 64 << 20
)

// Other is the load that is not idem's, per pool. The host pool excludes the Docker VM's own footprint (the VM pool
// accounts for it) and idem's native leases; the VM pool excludes idem's container leases, so unrelated containers
// show up there. Only what leases measure is subtracted: a young lease's unseen weight is not in the readings, so
// subtracting it would hide real load. Never negative.
func Other(s Sample, leases []Lease) (host, vm Pool) {
	host = s.Host.sub(s.VMHost)
	vm = s.VM
	for _, l := range leases {
		if l.Place == OnHost {
			host = host.sub(l.Measured)
		} else {
			vm = vm.sub(l.Measured)
		}
	}
	return host, vm
}

// held is what a lease was admitted for and counts at during its ramp.
func held(l Lease) Pool { return l.Weight }

// inUse is what each pool carries for the admission decision: what is measured, plus, for leases still inside the
// ramp window, the part of what they hold that has not shown up yet. A young lease so counts at
// max(measured, held).
func inUse(s Sample, leases []Lease, now time.Time) (host, vm Pool) {
	host, vm = s.Host, s.VM
	for _, l := range leases {
		if now.Sub(l.Admitted) >= RampWindow {
			continue
		}
		unseen := held(l).sub(l.Measured)
		host = host.add(unseen)
		if l.Place == InVM {
			vm = vm.add(unseen)
		}
	}
	return host, vm
}

// Decide says whether a job of weight want fits now, at ceiling percent of each pool it loads (both for a
// container job, the host only for a native one). A refusal's reason names the pool and the dimension. A job whose
// weight alone exceeds the ceiling is admitted only when no other lease is held, and the reason says so.
func Decide(s Sample, leases []Lease, want Pool, place Place, ceiling float64, now time.Time) (ok bool, why string) {
	if s.HostCap.CPU <= 0 || s.HostCap.Mem <= 0 {
		return false, "no capacity reading for the host"
	}
	if place == InVM && (s.VMCap.CPU <= 0 || s.VMCap.Mem <= 0) {
		return false, "no capacity reading for the Docker VM"
	}
	if s.MemPressure >= CriticalPressure {
		return false, "host memory pressure is critical"
	}
	if s.SwapOutBytesPerSec > SwapBlockBytesPerSec {
		return false, fmt.Sprintf("host swap-out is %.0f MiB/s", s.SwapOutBytesPerSec/(1<<20))
	}
	host, vm := inUse(s, leases, now)
	type check struct {
		pool, dim string
		used, cap float64
		want      float64
		mem       bool
	}
	checks := []check{}
	if place == InVM {
		checks = append(checks,
			check{"vm", "cpu", vm.CPU, s.VMCap.CPU, want.CPU, false},
			check{"vm", "mem", float64(vm.Mem), float64(s.VMCap.Mem), float64(want.Mem), true})
	}
	checks = append(checks,
		check{"host", "cpu", host.CPU, s.HostCap.CPU, want.CPU, false},
		check{"host", "mem", float64(host.Mem), float64(s.HostCap.Mem), float64(want.Mem), true})

	var refusal, oversized string
	for _, c := range checks {
		limit := c.cap * ceiling / 100
		if c.want > limit && oversized == "" {
			oversized = fmt.Sprintf("%s %s: %s wanted is over the %.0f%% ceiling (%s)", c.pool, c.dim, fmtAmount(c.want, c.mem), ceiling, fmtAmount(limit, c.mem))
		}
		if c.used+c.want > limit && refusal == "" {
			refusal = fmt.Sprintf("%s %s: %s in use + %s wanted is over the %.0f%% ceiling (%s)", c.pool, c.dim, fmtAmount(c.used, c.mem), fmtAmount(c.want, c.mem), ceiling, fmtAmount(limit, c.mem))
		}
	}
	if oversized != "" {
		if len(leases) == 0 {
			return true, "exceeds the ceiling on its own, admitted because no other lease is held (" + oversized + ")"
		}
		return false, oversized
	}
	if refusal != "" {
		return false, refusal
	}
	return true, ""
}

func fmtAmount(v float64, mem bool) string {
	if mem {
		return fmt.Sprintf("%.1f GiB", v/(1<<30))
	}
	return fmt.Sprintf("%.1f cores", v)
}
