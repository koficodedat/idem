package sched

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

// randomLease is a lease of any kind admission may meet: 0.4 leases of either lane and place, of any age, and 0.3
// leases with no lane (an ask and a grant, or only a weight, as older idem wrote them).
func randomLease(r *rand.Rand, i int, now time.Time) Lease {
	place := InVM
	if r.IntN(4) == 0 {
		place = OnHost
	}
	mem := int64(r.IntN(8*1024)+1) << 20
	measured := Pool{CPU: r.Float64() * 12, Mem: int64(r.Float64() * float64(mem))}
	admitted := now.Add(-time.Duration(r.IntN(600)) * time.Second)
	switch r.IntN(4) {
	case 0: // 0.3: an ask and a grant, maybe reduced
		ask := 0.5 + r.Float64()*11
		return Lease{ID: fmt.Sprint(i), Place: place, Ask: Pool{CPU: ask, Mem: mem}, Grant: Pool{CPU: ask * r.Float64(), Mem: mem},
			Admitted: admitted, Measured: measured}
	case 1: // before grants: a weight alone
		return Lease{ID: fmt.Sprint(i), Place: place, Weight: Pool{CPU: 0.5 + r.Float64()*11, Mem: mem}, Admitted: admitted, Measured: measured}
	}
	lane := Light
	if r.IntN(2) == 0 {
		lane = Heavy
	}
	l := lease04(fmt.Sprint(i), lane, place, admitted, mem, 0)
	l.Measured = measured
	return l
}

// P7 (Review Focus 6): no CPU reading reaches admission. Samples that differ only in the CPU that the host, the VM,
// the VM process and each lease use give the same decision.
func TestAdmissionIgnoresCPU(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 7))
	for i := 0; i < 5000; i++ {
		now := t0
		s := Sample{
			HostCap:            Pool{CPU: float64(1 + r.IntN(16)), Mem: int64(8+r.IntN(57)) << 30},
			VMCap:              Pool{CPU: float64(1 + r.IntN(16)), Mem: int64(2+r.IntN(31)) << 30},
			MemPressure:        1 + r.IntN(4),
			SwapOutBytesPerSec: float64(r.IntN(100) << 20),
		}
		s.Host.Mem = int64(r.Float64() * float64(s.HostCap.Mem))
		s.VM.Mem = int64(r.Float64() * float64(s.VMCap.Mem))
		s.VMHost.Mem = int64(r.Float64() * float64(s.VM.Mem))
		var leases []Lease
		for j := r.IntN(5); j > 0; j-- {
			leases = append(leases, randomLease(r, j, now))
		}
		mem := int64(r.IntN(16*1024)+1) << 20
		lane := []Lane{Light, Heavy}[r.IntN(2)]
		place := []Place{InVM, OnHost}[r.IntN(2)]
		ceiling := []float64{70, 85, 100}[r.IntN(3)]
		width := 1 + r.IntN(2)

		cpu := func() {
			s.Host.CPU, s.VM.CPU, s.VMHost.CPU, s.Load1 = r.Float64()*16, r.Float64()*16, r.Float64()*4, r.Float64()*40
			for k := range leases {
				leases[k].Measured.CPU = r.Float64() * 16
			}
		}
		cpu()
		a := Admission(s, leases, mem, lane, place, ceiling, width, now)
		cpu()
		b := Admission(s, leases, mem, lane, place, ceiling, width, now)
		if a.OK != b.OK || a.Kind != b.Kind || a.Why != b.Why || a.OtherBelowMem != b.OtherBelowMem || a.Quota != b.Quota {
			t.Fatalf("case %d: a CPU reading changed the decision:\n%+v\n%+v", i, a, b)
		}
	}
}

// simLease is the ground truth for one lease in the memory property: what it asks, what it really uses, and its lane
// as 0.4 must read it.
type simLease struct {
	l     Lease
	heavy bool
}

// counted is what the design says a lease weighs in memory (§4.8.3): a light lease past its first 30 s at what it
// measures, a young or heavy lease at max(measured, memory ask).
func (s simLease) counted(now time.Time, ask int64) int64 {
	m := s.l.Measured.Mem
	if (s.heavy || now.Sub(s.l.Admitted) < 30*time.Second) && ask > m {
		return ask
	}
	return m
}

// P8: random admissions, releases and measurements over fake time. After each admission the memory every lease is
// counted at (above) plus the memory that is not idem's stays under the ceiling in each pool the job loads, except
// for an oversized job admitted alone. The sum is computed from the ground truth, not from the sample admission
// reads, so a rule that undercounts a lease (a heavy lease at its measured memory after its ramp, say) fails here.
func TestMemoryStaysUnderTheCeiling(t *testing.T) {
	for seed := uint64(1); seed <= 20; seed++ {
		r := rand.New(rand.NewPCG(seed, 8))
		hostCap := Pool{CPU: 12, Mem: 32 << 30}
		vmCap := Pool{CPU: 12, Mem: int64(8+r.IntN(17)) << 30}
		ceiling := []float64{85, 100, 70}[seed%3]
		now := t0
		var live []simLease
		asks := map[string]int64{}
		otherHost, otherVM := int64(4<<30), int64(1<<30)
		admitted := 0
		for step := 0; step < 400; step++ {
			now = now.Add(time.Duration(1+r.IntN(20)) * time.Second)
			// Releases, and every lease's use moves between 0 and its ask; other memory drifts.
			kept := live[:0]
			for _, sl := range live {
				if r.IntN(10) == 0 {
					continue
				}
				sl.l.Measured.Mem = int64(r.Float64() * float64(asks[sl.l.ID]))
				kept = append(kept, sl)
			}
			live = kept
			otherHost = clamp(otherHost+int64(r.IntN(2<<30))-1<<30, 0, 20<<30)
			otherVM = clamp(otherVM+int64(r.IntN(1<<30))-1<<29, 0, 4<<30)
			// Sometimes a 0.3 idem admits a job by its own rules: a lease with no lane.
			if r.IntN(15) == 0 {
				id := fmt.Sprintf("old-%d-%d", seed, step)
				mem := int64(r.IntN(3*1024)+1) << 20
				ask := 0.5 + r.Float64()*11
				l := Lease{ID: id, Place: InVM, Ask: Pool{CPU: ask, Mem: mem}, Grant: Pool{CPU: ask, Mem: mem}, Admitted: now}
				asks[id] = mem
				live = append(live, simLease{l, ask >= vmCap.CPU/2}) // design §4.8.1: heavy at half the VM's CPUs
			}

			// The machine as a sampler would read it.
			var leases []Lease
			var vmMeasured, hostMeasured int64
			for _, sl := range live {
				leases = append(leases, sl.l)
				if sl.l.Place == InVM {
					vmMeasured += sl.l.Measured.Mem
				} else {
					hostMeasured += sl.l.Measured.Mem
				}
			}
			s := Sample{HostCap: hostCap, VMCap: vmCap, MemPressure: 2}
			s.VM.Mem = otherVM + vmMeasured
			s.VMHost.Mem = s.VM.Mem
			s.Host.Mem = otherHost + s.VMHost.Mem + hostMeasured

			lane := Light
			if r.IntN(3) == 0 {
				lane = Heavy
			}
			place := InVM
			if r.IntN(4) == 0 {
				place = OnHost
			}
			mem := int64(r.IntN(6*1024)+1) << 20
			if r.IntN(40) == 0 {
				mem = 40 << 30 // over any ceiling here
			}
			d := Admission(s, leases, mem, lane, place, ceiling, 1, now)
			if !d.OK {
				continue
			}
			admitted++
			id := fmt.Sprintf("%d-%d", seed, step)
			l := lease04(id, lane, place, now, mem, 0)
			asks[id] = mem
			alone := len(live) == 0
			live = append(live, simLease{l, lane == Heavy})
			if alone && (float64(mem) > float64(hostCap.Mem)*ceiling/100 || place == InVM && float64(mem) > float64(vmCap.Mem)*ceiling/100) {
				continue // a lone oversized job: admitted over the ceiling on purpose, and says so
			}
			var vmSum, hostSum int64
			for _, sl := range live {
				c := sl.counted(now, asks[sl.l.ID])
				hostSum += c
				if sl.l.Place == InVM {
					vmSum += c
				}
			}
			if lim := float64(hostCap.Mem) * ceiling / 100; float64(otherHost+otherVM+hostSum) > lim {
				t.Fatalf("seed %d step %d: host: other %d + leases %d is over the ceiling %.0f after admitting %s %s %d (%d leases)",
					seed, step, otherHost+otherVM, hostSum, lim, lane, placeName(place), mem, len(live))
			}
			if lim := float64(vmCap.Mem) * ceiling / 100; place == InVM && float64(otherVM+vmSum) > lim {
				t.Fatalf("seed %d step %d: vm: other %d + leases %d is over the ceiling %.0f after admitting %s %d (%d leases)",
					seed, step, otherVM, vmSum, lim, lane, mem, len(live))
			}
		}
		if admitted < 20 {
			t.Errorf("seed %d: only %d admissions: the property was barely exercised", seed, admitted)
		}
	}
}

func clamp(v, lo, hi int64) int64 { return max(lo, min(v, hi)) }

func placeName(p Place) string {
	if p == OnHost {
		return "native"
	}
	return "container"
}
