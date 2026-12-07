package sched

import (
	"math"
	"time"
)

// Lane is the queue a job waits in (design §4.8.3, §4.8.4). Heavy jobs wait for a slot in the heavy lane, which
// `heavy-lane` jobs may hold at once; light jobs never wait for it. Each lane is a FIFO across repos and worktrees.
type Lane string

const (
	Light Lane = "light"
	Heavy Lane = "heavy"
)

// KindLane is a heavy job waiting for the heavy slot.
const KindLane = "lane"

// HeavyQueuedPrefix starts the note of a heavy job that waits for the heavy lane: behind the job that holds the
// slot, or behind the heavy ticket ahead of it.
const HeavyQueuedPrefix = "queued for the heavy lane behind "

// orLight is l, or Light for a ticket from an older idem (no lane) or a lane this idem does not know.
func (l Lane) orLight() Lane {
	if l == Heavy {
		return Heavy
	}
	return Light
}

// LaneOfLegacy is the lane of a lease written before 0.4, which records none (design §4.8.1): heavy when its CPU ask
// or grant is at least half of vmCPUs, and light otherwise. The ask counts, so a 0.3 job running on a reduced grant
// still holds the heavy slot. A lease older still has only a weight, which stands for both. Admission passes the
// Docker VM's CPUs, or the host's when there is no VM reading (a native job); vmCPUs 0 reads every lease as light.
func LaneOfLegacy(l Lease, vmCPUs float64) Lane {
	cpu := math.Max(l.Ask.CPU, l.Grant.CPU)
	if l.Ask == (Pool{}) && l.Grant == (Pool{}) {
		cpu = l.Weight.CPU
	}
	if vmCPUs > 0 && cpu >= vmCPUs/2-tolerance {
		return Heavy
	}
	return Light
}

// laneOf is the lane a lease holds: the one it records, else what LaneOfLegacy reads from its CPU figures.
func laneOf(l Lease, vmCPUs float64) Lane {
	switch l.Lane {
	case Heavy, Light:
		return l.Lane
	}
	return LaneOfLegacy(l, vmCPUs)
}

// laneCPUs is the CPU count an old lease is measured against: the Docker VM's, or the host's for a native run on
// a machine with no VM reading.
func laneCPUs(s Sample) float64 {
	if s.VMCap.CPU > 0 {
		return s.VMCap.CPU
	}
	return s.HostCap.CPU
}

// HeavyQuota is a heavy container's CPU quota (design §4.8.4): ceiling percent of the VM's CPUs, rounded down to
// 0.01 core so Docker accepts it. It is the whole VM at a ceiling of 100.
func HeavyQuota(vmCPUs, ceiling float64) float64 {
	return math.Floor(vmCPUs*ceiling+1e-6) / 100
}

// HeavyShares is a heavy container's CPU weight (`--cpu-shares`; cgroup v2 weight 59 with runc 1.5.1). A light one gets
// Docker's default. Proposed (design §4.8.4).
const HeavyShares = 512

// LaneCap is the cap a heavy job's lease shows older readers (Decision.LegacyCPU): HeavyQuota of the VM's CPUs, or of
// the host's with no VM reading. 0 with neither.
func LaneCap(s Sample, ceiling float64) float64 { return HeavyQuota(laneCPUs(s), ceiling) }

// IdemCPUs is the IDEM_CPUS a container job's steps get when it starts (design §4.8.4): the whole cores free under the
// heavy quota, floor(cap − other host CPU − the measured CPU of idem's other running jobs), at least min(2, floor(cap))
// and at least 1, at most max(1, floor(cap)), where cap is ceiling percent of the VM's CPUs. It is advice and decides
// nothing; others are the leases held when the job starts, its own not among them.
func IdemCPUs(s Sample, others []Lease, ceiling float64) int {
	capCPUs := s.VMCap.CPU * ceiling / 100
	limit := math.Floor(capCPUs + 1e-9)
	hostOther, _ := Other(s, others)
	free := capCPUs - hostOther.CPU
	for _, l := range others {
		free -= l.Measured.CPU
	}
	n := math.Floor(free + 1e-9)
	lo, hi := math.Max(1, math.Min(2, limit)), math.Max(1, limit)
	return int(math.Min(math.Max(n, lo), hi))
}

// leaseWeight is the Weight a 0.4 lease writes for older readers (design §4.8.1): the cap for a heavy job
// (Decision.LegacyCPU), else 1 core, and its memory ask. Ask and Grant stay zero, so an idem 0.3 reads this weight.
func leaseWeight(cpu float64, memAsk int64) Pool {
	if cpu > 0 {
		return Pool{CPU: cpu, Mem: memAsk}
	}
	return Pool{CPU: 1, Mem: memAsk}
}

// memAskOf is the memory a lease asked for: a 0.3 lease's grant (its memory is never reduced) or ask, else the
// weight a 0.4 lease, or one from before grants, writes.
func memAskOf(l Lease) int64 {
	switch {
	case l.Grant.Mem > 0:
		return l.Grant.Mem
	case l.Ask.Mem > 0:
		return l.Ask.Mem
	}
	return l.Weight.Mem
}

// holderName names a job for a queue note: "alpha e2e @ 3f1c2ab".
func holderName(repo, job, sha string) string {
	s := orStr(repo, "another run")
	if job != "" {
		s += " " + job
	}
	if sha != "" {
		s += " @ " + sha[:min(len(sha), 7)]
	}
	return s
}

// laneWhy is the note of a heavy job waiting for the slot: behind the oldest heavy lease, with how long it has run.
func laneWhy(held []Lease, now time.Time) string {
	first := held[0]
	for _, l := range held[1:] {
		if l.Admitted.Before(first.Admitted) {
			first = l
		}
	}
	return HeavyQueuedPrefix + holderName(first.Repo, first.Job, first.Sha) + ranFor(now.Sub(first.Admitted))
}

// ranFor is " (2m10s)", how long the holder has run or waited, rounded to 10 s. A holder that started under 10 s ago has no
// age to show: "(0s)" reads as noise.
func ranFor(d time.Duration) string {
	d = d.Round(10 * time.Second)
	if d <= 0 {
		return ""
	}
	return " (" + d.String() + ")"
}

// LaneOf is the lane a lease holds, for the views: the one it records, else what LaneOfLegacy reads from the CPU
// counts of the sample (a lease with no lane is light when there is no reading).
func LaneOf(l Lease, s Sample) Lane { return laneOf(l, laneCPUs(s)) }
