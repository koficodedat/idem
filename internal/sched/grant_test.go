package sched

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestFloor(t *testing.T) {
	for _, tc := range []struct {
		ask, poolCeiling, want float64
	}{
		{9, 10.2, 2.25},    // 25% of the ask
		{4, 10.2, 2},       // at least 2 cores
		{1.5, 10.2, 1.5},   // never more than the ask
		{0.55, 10.2, 0.55}, // a small learned ask is all or nothing
		{9, 3.4, 2.25},     // a small VM's ceiling is above the floor
		{9, 1.7, 1.7},      // and caps it when it is below
		{1, 0.85, 0.85},    // a 1-core ask on a 1-core VM
		{40, 0, 10},        // no cap given
	} {
		if got := Floor(tc.ask, tc.poolCeiling); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("Floor(%v, %v) = %v, want %v", tc.ask, tc.poolCeiling, got, tc.want)
		}
	}
}

// TestGrantAdmission covers the CPU-granting admission load still uses until its callers move to Admission.
func TestGrantAdmission(t *testing.T) {
	young := t0.Add(-10 * time.Second) // inside the 30 s ramp
	old := t0.Add(-40 * time.Second)   // past it
	held := []Lease{lease(old, Pool{1, gib}, Pool{CPU: 0.2, Mem: gib / 4}, InVM)}
	hostCPU := func(v float64) func(*Sample) { return func(s *Sample) { s.Host.CPU = v } }
	for _, tc := range []struct {
		name      string
		mut       func(*Sample)
		leases    []Lease
		ask       Pool
		place     Place
		wantOK    bool
		wantGrant float64 // the CPU grant; its memory must be the memory ask when OK, zero otherwise
		wantFloor float64
		wantKind  string
		wantWhy   string // substring of Why ("" means Why must be empty)
		wantOther bool   // OtherBelowFloor
	}{
		// The reported shape: a 9-core ask, ceiling 10.2, other load 1.9 to 3.2 cores.
		{"9 cores asked, 7 free: granted 7", hostCPU(3.2), nil, Pool{9, 4 * gib}, InVM, true, 7.0, 2.25, "", "", false},
		{"9 cores asked, 7.7 free: granted 7.7", hostCPU(2.5), nil, Pool{9, 4 * gib}, InVM, true, 7.7, 2.25, "", "", false},
		{"9 cores asked, 8.3 free: granted 8.3, not 8.2", hostCPU(1.9), nil, Pool{9, 4 * gib}, InVM, true, 8.3, 2.25, "", "", false},
		{"other load alone leaves less than the floor", hostCPU(9.0), nil, Pool{9, 4 * gib}, InVM, false, 0, 2.25,
			KindOtherCPU, "other load on the host is 8.4 cores, the ceiling 10.2; this job needs at least 2.3 (asks 9.0)", true},

		// The floor edge: the admission test uses the unrounded fit, the grant never goes below the floor.
		{"2.26 free: rounding down is raised to the floor", hostCPU(7.94), nil, Pool{9, gib}, InVM, true, 2.25, 2.25, "", "", false},
		{"exactly the floor free is admitted", hostCPU(7.95), nil, Pool{9, gib}, InVM, true, 2.25, 2.25, "", "", false},
		{"just under the floor waits", hostCPU(7.96), nil, Pool{9, gib}, InVM, false, 0, 2.25,
			KindCPU, "host cpu: 2.2 cores free, needs at least 2.3 (asks 9.0)", false},

		// The §4.8.3 examples.
		{"a 1-core ask on an idle 1-core VM is granted 0.85",
			func(s *Sample) { s.VMCap = Pool{1, 8 * gib}; s.VM = Pool{} }, nil, Pool{1, gib}, InVM, true, 0.85, 0.85, "", "", false},
		{"a 4.55-core ask that fits is granted whole, not rounded", nil, nil, Pool{4.55, gib}, InVM, true, 4.55, 2, "", "", false},
		{"a 0.55-core ask is granted whole, not rounded", nil, nil, Pool{0.55, gib}, InVM, true, 0.55, 0.55, "", "", false},
		{"an ask of 2 cores is all or nothing", hostCPU(8.7), nil, Pool{2, gib}, InVM, false, 0, 2,
			KindCPU, "host cpu: 1.5 cores free, needs at least 2.0 (asks 2.0)", false},

		// A CPU ask over the ceiling is not special for a container job; a memory ask is.
		{"11 cores asked with a lease held: granted what fits", nil, held, Pool{11, gib}, InVM, true, 6.3, 2.75, "", "", false},
		{"memory over the ceiling alone is admitted and says so", nil, nil, Pool{1, 16 * gib}, InVM, true, 1, 1, "",
			"exceeds the ceiling on its own", false},
		{"memory over the ceiling waits while a lease is held", nil, held, Pool{1, 16 * gib}, InVM, false, 0, 1,
			KindOversized, "vm mem: 16.0 GiB wanted is over the 85% ceiling (14.9 GiB)", false},

		// Memory is all or nothing.
		{"cpu fits, memory does not: wait with no grant",
			func(s *Sample) { s.VM.Mem = 12 * gib },
			[]Lease{lease(old, Pool{1, 4 * gib}, Pool{CPU: 0.2, Mem: 4 * gib}, InVM)},
			Pool{1, 4 * gib}, InVM, false, 0, 1, KindMem, "vm mem", false},
		{"other memory alone leaves too little", nil, nil, Pool{1, 8 * gib}, InVM, false, 0, 1,
			KindOtherMem, "other load on the vm is 8.1 GiB, the ceiling 14.9 GiB; this job needs 8.0 GiB", true},

		// Native runs get no grant: all or nothing on the host pool, oversized when alone (§4.8.7).
		{"native: 9 asked with 7 free waits", hostCPU(3.2), nil, Pool{9, gib}, OnHost, false, 0, 9,
			KindOtherCPU, "this job needs 9.0", true},
		{"native: a lease's load keeps it out, not other load", hostCPU(3.2),
			[]Lease{lease(old, Pool{2, gib}, Pool{CPU: 2, Mem: gib}, OnHost)}, Pool{8, gib}, OnHost, false, 0, 8,
			KindCPU, "host cpu: 7.0 cores free, needs 8.0", false},
		{"native: a whole fit is granted whole", hostCPU(3.2), nil, Pool{7, gib}, OnHost, true, 7, 7, "", "", false},
		{"native: 11 asked alone is admitted", nil, nil, Pool{11, gib}, OnHost, true, 11, 11, "", "exceeds the ceiling on its own", false},
		{"native: 11 asked with a lease held waits", nil, held, Pool{11, gib}, OnHost, false, 0, 11,
			KindOversized, "host cpu: 11.0 cores wanted is over the 85% ceiling (10.2 cores)", false},
		{"native: ignores a full VM", func(s *Sample) { s.VM.CPU = 11 }, nil, Pool{2, gib}, OnHost, true, 2, 2, "", "", false},

		// The ramp: a young lease counts at max(measured, held).
		{"ramp: a young lease's unseen weight counts",
			func(s *Sample) { s.VM.CPU = 3; s.Host.CPU = 3 },
			[]Lease{lease(young, Pool{8, gib}, Pool{CPU: 0.5, Mem: gib / 2}, InVM)},
			Pool{4, gib}, InVM, false, 0, 2, KindCPU, "vm cpu: 0.0 cores free", false},
		{"ramp over: the same lease counts as measured",
			func(s *Sample) { s.VM.CPU = 3; s.Host.CPU = 3 },
			[]Lease{lease(old, Pool{8, gib}, Pool{CPU: 0.5, Mem: gib / 2}, InVM)},
			Pool{4, gib}, InVM, true, 4, 2, "", "", false},
		{"ramp: a young lease above its weight adds nothing extra",
			func(s *Sample) { s.VM.CPU = 3; s.Host.CPU = 3 },
			[]Lease{lease(young, Pool{1, gib}, Pool{CPU: 3, Mem: 2 * gib}, InVM)},
			Pool{4, gib}, InVM, true, 4, 2, "", "", false},

		// A small VM caps the floor and the grant, and never makes a job impossible.
		{"4-CPU VM: granted at most its ceiling",
			func(s *Sample) { s.VMCap = Pool{4, 8 * gib}; s.VM = Pool{} }, nil, Pool{9, gib}, InVM, true, 3.4, 2.25, "", "", false},
		{"2-CPU VM: the floor is its ceiling",
			func(s *Sample) { s.VMCap = Pool{2, 8 * gib}; s.VM = Pool{} }, nil, Pool{9, gib}, InVM, true, 1.7, 1.7, "", "", false},

		// Blocks that do not depend on the ask, as in Admission.
		{"pressure level 2 does not block", func(s *Sample) { s.MemPressure = 2 }, nil, Pool{1, gib}, InVM, true, 1, 1, "", "", false},
		{"pressure level 4 blocks", func(s *Sample) { s.MemPressure = 4 }, nil, Pool{1, gib}, InVM, false, 0, 0,
			KindPressure, "host memory pressure", false},
		{"pressure blocks even a job too big for the ceiling", func(s *Sample) { s.MemPressure = 4 }, nil, Pool{11, gib}, InVM, false, 0, 0,
			KindPressure, "host memory pressure", false},
		{"heavy swap-out blocks", func(s *Sample) { s.SwapOutBytesPerSec = 200 << 20 }, nil, Pool{1, gib}, InVM, false, 0, 0,
			KindSwap, "host swap", false},
		{"no host capacity reading", func(s *Sample) { s.HostCap = Pool{} }, nil, Pool{1, gib}, InVM, false, 0, 0,
			KindNoReading, "no capacity reading", false},
		{"no VM capacity reading blocks a container job", func(s *Sample) { s.VMCap = Pool{} }, nil, Pool{1, gib}, InVM, false, 0, 0,
			KindNoReading, "no capacity reading", false},
		{"no VM capacity reading does not block a native job", func(s *Sample) { s.VMCap = Pool{} }, nil, Pool{1, gib}, OnHost, true, 1, 1, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base()
			if tc.mut != nil {
				tc.mut(&s)
			}
			d := GrantAdmission(s, tc.leases, tc.ask, tc.place, 85, t0)
			if d.OK != tc.wantOK {
				t.Fatalf("OK = %v (%s: %q), want %v", d.OK, d.Kind, d.Why, tc.wantOK)
			}
			wantGrant := Pool{}
			if tc.wantOK {
				wantGrant = Pool{CPU: tc.wantGrant, Mem: tc.ask.Mem}
			}
			// The grant is compared exactly: it must be the plain 0.1-core value, not float noise next to it.
			if d.Grant != wantGrant {
				t.Errorf("Grant = %+v, want %+v", d.Grant, wantGrant)
			}
			if math.Abs(d.Floor-tc.wantFloor) > 1e-9 {
				t.Errorf("Floor = %v, want %v", d.Floor, tc.wantFloor)
			}
			if d.Kind != tc.wantKind {
				t.Errorf("Kind = %q, want %q", d.Kind, tc.wantKind)
			}
			if tc.wantWhy != "" && !strings.Contains(d.Why, tc.wantWhy) {
				t.Errorf("Why = %q, want containing %q", d.Why, tc.wantWhy)
			}
			if tc.wantWhy == "" && d.Why != "" {
				t.Errorf("Why = %q, want empty", d.Why)
			}
			if d.OtherBelowFloor != tc.wantOther {
				t.Errorf("OtherBelowFloor = %v, want %v", d.OtherBelowFloor, tc.wantOther)
			}
		})
	}
}

func TestGrantAdmissionReportsOtherCPUAndFit(t *testing.T) {
	s := base()
	s.Host.CPU = 1.9
	d := GrantAdmission(s, nil, Pool{9, 4 * gib}, InVM, 85, t0)
	if math.Abs(d.OtherCPU-1.3) > 1e-9 {
		t.Errorf("OtherCPU = %v, want 1.3 (host use less the VM's own footprint)", d.OtherCPU)
	}
	if math.Abs(d.Fit-8.3) > 1e-9 {
		t.Errorf("Fit = %v, want 8.3", d.Fit)
	}
	if d.Grant.CPU != 8.3 {
		t.Errorf("Grant.CPU = %v, want 8.3 exactly", d.Grant.CPU)
	}
}

func TestFreeCPU(t *testing.T) {
	s := base()
	if got := FreeCPU(s, nil, InVM, 85, t0); math.Abs(got-6.3) > 1e-9 {
		t.Errorf("container job: FreeCPU = %v, want 6.3 (the host has less room than the VM)", got)
	}
	s.VM.CPU = 9
	if got := FreeCPU(s, nil, InVM, 85, t0); math.Abs(got-1.2) > 1e-9 {
		t.Errorf("container job, busy VM: FreeCPU = %v, want 1.2", got)
	}
	if got := FreeCPU(s, nil, OnHost, 85, t0); math.Abs(got-6.3) > 1e-9 {
		t.Errorf("native job: FreeCPU = %v, want 6.3 (the VM does not count)", got)
	}
	s.Host.CPU = 11
	if got := FreeCPU(s, nil, OnHost, 85, t0); got != 0 {
		t.Errorf("over the ceiling: FreeCPU = %v, want 0", got)
	}
}

// TestGrantNeverAboveHeadroomNorBelowFloor walks a grid of asks and host loads, with float values as they come.
func TestGrantNeverAboveHeadroomNorBelowFloor(t *testing.T) {
	for _, vmCPUs := range []float64{12, 4, 2, 1} {
		for a := 10; a <= 240; a++ {
			ask := float64(a) * 0.05
			for u := 0; u <= 240; u++ {
				s := base()
				s.VMCap.CPU = vmCPUs
				s.VM = Pool{}
				s.Host.CPU = float64(u) * 0.05
				d := GrantAdmission(s, nil, Pool{ask, gib}, InVM, 85, t0)
				if !d.OK {
					if d.Fit >= d.Floor-1e-9 {
						t.Fatalf("vm %v ask %v used %v: refused with fit %v at or above floor %v (%s)", vmCPUs, ask, s.Host.CPU, d.Fit, d.Floor, d.Why)
					}
					continue
				}
				g := d.Grant.CPU
				if g < d.Floor-1e-9 || g > d.Fit+1e-9 || g > ask {
					t.Fatalf("vm %v ask %v used %v: grant %v outside [floor %v, fit %v]", vmCPUs, ask, s.Host.CPU, g, d.Floor, d.Fit)
				}
				if g != ask && g != d.Floor && g != math.Round(g*10)/10 {
					t.Fatalf("vm %v ask %v used %v: grant %v is not the ask, the floor or a plain 0.1 step", vmCPUs, ask, s.Host.CPU, g)
				}
			}
		}
	}
}

// TestNativeNeedsTextHasNoAsk: a native run's floor is its whole ask, so the text says "needs X", not "needs at
// least X (asks X)".
func TestNativeNeedsTextHasNoAsk(t *testing.T) {
	s := base()
	s.Host.CPU = 9
	for _, ask := range []float64{9, 4} {
		d := GrantAdmission(s, nil, Pool{ask, gib}, OnHost, 85, t0)
		if d.OK || strings.Contains(d.Why, "at least") || strings.Contains(d.Why, "asks") {
			t.Errorf("ask %v: %q", ask, d.Why)
		}
	}
}

// TestOtherLoadMessageNeverPrintsFloorAboveCeiling: on a tiny VM the floor equals the pool's ceiling, so a floor
// rounded up to a tenth could print above the ceiling rounded to a tenth.
func TestOtherLoadMessageNeverPrintsFloorAboveCeiling(t *testing.T) {
	for _, vmCPUs := range []float64{1.46, 1.5, 1.2, 1.3, 1.45, 1.1, 1.0, 0.7} {
		s := base()
		s.VMCap.CPU = vmCPUs
		s.VM = Pool{CPU: vmCPUs}
		d := GrantAdmission(s, nil, Pool{9, gib}, InVM, 85, t0)
		if d.Kind != KindOtherCPU {
			t.Fatalf("vm %v: kind %q (%s)", vmCPUs, d.Kind, d.Why)
		}
		var ceil, floor float64
		if _, err := fmt.Sscanf(d.Why, "other load on the vm is %f cores, the ceiling %f; this job needs at least %f", new(float64), &ceil, &floor); err != nil {
			t.Fatalf("vm %v: %q: %v", vmCPUs, d.Why, err)
		}
		if floor > ceil+1e-9 {
			t.Errorf("vm %v: prints floor %v above ceiling %v: %q", vmCPUs, floor, ceil, d.Why)
		}
	}
}
