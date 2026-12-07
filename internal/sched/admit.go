package sched

import (
	"fmt"
	"time"
)

// Proposed constants (design §4.8.3, §4.8.10): set from the first week of observe data.
const (
	// RampWindow is how long a new lease counts at its memory ask when it measures less: its memory has not shown
	// yet. A heavy lease counts so for its whole life. Proposed (design §4.8.3).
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

// inUse is the memory each pool carries for the admission decision (design §4.8.3): what is measured, plus the part
// of each lease's memory ask that has not shown up yet, for a lease inside the ramp window and for a heavy lease at
// any age. Such a lease so counts at max(measured, memory ask); any other at what it measures. No CPU figure enters.
// The ramp is judged when the sample started (s.At), when that is before now: memory a lease takes after that is
// not in the sample, so a lease the sample cannot show yet still counts at its ask, however late the decision.
func inUse(s Sample, leases []Lease, now time.Time) (host, vm int64) {
	host, vm = s.Host.Mem, s.VM.Mem
	cpus := laneCPUs(s)
	at := now
	if !s.At.IsZero() && s.At.Before(at) {
		at = s.At
	}
	for _, l := range leases {
		if laneOf(l, cpus) != Heavy && at.Sub(l.Admitted) >= RampWindow {
			continue
		}
		unseen := memAskOf(l) - l.Measured.Mem
		if unseen <= 0 {
			continue
		}
		host += unseen
		if l.Place == InVM {
			vm += unseen
		}
	}
	return host, vm
}

func fmtAmount(v float64, mem bool) string {
	if mem {
		return fmt.Sprintf("%.1f GiB", v/(1<<30))
	}
	return fmt.Sprintf("%.1f cores", v)
}
