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

// held is what a lease was granted and counts at during its ramp.
func held(l Lease) Pool { return l.Grant }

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

func fmtAmount(v float64, mem bool) string {
	if mem {
		return fmt.Sprintf("%.1f GiB", v/(1<<30))
	}
	return fmt.Sprintf("%.1f cores", v)
}
