// Package sched is the machine scheduler's pure core (design §4.8): what the machine has, what idem's own leases
// use, how much is someone else's, and whether one more job fits. It does no I/O; samplers and the lease store
// feed it.
package sched

import "time"

// Pool is an amount of CPU and memory: a capacity or what is in use, in cores and bytes.
type Pool struct {
	CPU float64
	Mem int64
}

func (p Pool) add(q Pool) Pool { return Pool{CPU: p.CPU + q.CPU, Mem: p.Mem + q.Mem} }

// sub is p − q, never below zero in either dimension.
func (p Pool) sub(q Pool) Pool {
	r := Pool{CPU: p.CPU - q.CPU, Mem: p.Mem - q.Mem}
	if r.CPU < 0 {
		r.CPU = 0
	}
	if r.Mem < 0 {
		r.Mem = 0
	}
	return r
}

// Sample is one reading of the machine.
type Sample struct {
	At time.Time
	// Host is what the machine uses and HostCap what it has. On macOS Host.Mem is HostCap.Mem × (100 − free%) from
	// memory_pressure, and Host.CPU is utilisation over an interval times the cores, never the load average.
	Host, HostCap Pool
	// VM is what containers use inside the Docker VM (container stats, summed over all containers, idem's or not)
	// and VMCap the VM's allocation. VMHost is the VM process's own footprint on the host. Host "other" excludes
	// it, so the VM is not counted twice.
	VM, VMCap, VMHost Pool
	// Load1 is the 1-minute load average. It is recorded and never decided on.
	Load1 float64
	// MemPressure is the kernel's level: 1 normal, 2 warning, 4 critical. An idle Mac sits at 2.
	MemPressure int
	// SwapOutBytesPerSec is the swap-out rate over the last interval.
	SwapOutBytesPerSec float64
}

// Place is where a lease's work runs.
type Place int

const (
	// InVM is a container in the Docker VM. It loads the VM pool and, through the VM process, the host pool.
	InVM Place = iota
	// OnHost is a native run or an `idem lock` command. It loads the host pool only.
	OnHost
)

// Lease is a running job's claim on the machine.
type Lease struct {
	ID, Repo, Sha, Job string
	Place              Place
	// Lane is the lane the job holds (design §4.8.1). A lease written before 0.4 has none; LaneOfLegacy reads it.
	Lane Lane `json:",omitempty"`
	// Quota is a heavy container job's CPU quota in cores; zero for any other lease.
	Quota float64 `json:",omitempty"`
	// Ask is what a 0.3 job wanted and Grant what it was admitted for. A 0.4 lease leaves both zero and writes Weight
	// as {its quota, or 1 core; its memory ask}, so an idem 0.3, which reads Weight when Ask and Grant are zero,
	// counts a heavy lease at the cap. A lease with only a Weight is read as both ask and grant.
	Ask, Grant Pool
	Weight     Pool
	Admitted   time.Time // for the ramp window
	Measured   Pool      // what it uses now, from container stats or the process tree
}
