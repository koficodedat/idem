package sched

import (
	"strings"
	"testing"
	"time"
)

// lease04 is a lease as 0.4 writes it: a lane, Ask and Grant zero, and Weight {the quota or 1 core, the memory ask}.
func lease04(id string, lane Lane, place Place, admitted time.Time, memAsk, measured int64) Lease {
	quota := 0.0
	if lane == Heavy && place == InVM {
		quota = 10.2
	}
	w := 1.0
	if quota > 0 {
		w = quota
	}
	return Lease{ID: id, Repo: "alpha", Sha: "3f1c2abdeadbeef", Job: "e2e", Place: place, Lane: lane, Quota: quota,
		Weight: Pool{CPU: w, Mem: memAsk}, Admitted: admitted, Measured: Pool{CPU: 0.5, Mem: measured}}
}

func TestMemoryAdmission(t *testing.T) {
	young := t0.Add(-10 * time.Second) // inside the 30 s ramp
	old := t0.Add(-40 * time.Second)   // past it
	held := []Lease{lease04("l1", Light, InVM, old, gib, gib/4)}
	for _, tc := range []struct {
		name      string
		mut       func(*Sample)
		leases    []Lease
		mem       int64
		lane      Lane
		place     Place
		width     int
		wantOK    bool
		wantKind  string
		wantWhy   string // substring of Why ("" means Why must be empty)
		wantOther bool   // OtherBelowMem
	}{
		{"a light job whose memory fits starts", nil, nil, 4 * gib, Light, InVM, 1, true, "", "", false},
		{"a busy CPU never delays a job", func(s *Sample) { s.Host.CPU, s.VM.CPU, s.VMHost.CPU = 11.9, 11.9, 3 }, nil,
			4 * gib, Light, InVM, 1, true, "", "", false},
		{"a busy CPU never delays a heavy job", func(s *Sample) { s.Host.CPU, s.VM.CPU = 11.9, 11.9 }, nil,
			4 * gib, Heavy, InVM, 1, true, "", "", false},

		// Memory is all or nothing.
		{"memory does not fit beside a lease",
			func(s *Sample) { s.VM.Mem = 12 * gib },
			[]Lease{lease04("l1", Light, InVM, old, 4*gib, 4*gib)},
			4 * gib, Light, InVM, 1, false, KindMem, "vm mem: 12.0 GiB in use + 4.0 GiB wanted is over the 85% ceiling (14.9 GiB)", false},
		{"other memory alone leaves too little", nil, nil, 8 * gib, Light, InVM, 1, false,
			KindOtherMem, "other load on the vm is 8.1 GiB, the ceiling 14.9 GiB; this job needs 8.0 GiB", true},
		{"memory over the ceiling alone is admitted and says so", nil, nil, 16 * gib, Light, InVM, 1, true, "",
			"exceeds the ceiling on its own, admitted because no other lease is held (vm mem: 16.0 GiB wanted is over the 85% ceiling (14.9 GiB))", false},
		{"memory over the ceiling waits while a lease is held", nil, held, 16 * gib, Light, InVM, 1, false,
			KindOversized, "vm mem: 16.0 GiB wanted is over the 85% ceiling (14.9 GiB)", false},

		// Native runs and `idem lock` load the host only (§4.8.7).
		{"native: ignores a full VM", func(s *Sample) { s.VM.Mem = 17 * gib }, nil, gib, Light, OnHost, 1, true, "", "", false},
		{"native: over the host ceiling alone is admitted", nil, nil, 28 * gib, Light, OnHost, 1, true, "",
			"exceeds the ceiling on its own", false},
		{"native: over the host ceiling waits while a lease is held", nil, held, 28 * gib, Light, OnHost, 1, false,
			KindOversized, "host mem: 28.0 GiB wanted is over the 85% ceiling (27.2 GiB)", false},

		// The ramp: a young lease counts at max(measured, memory ask), then at what it measures.
		{"ramp: a young lease's unseen memory counts",
			nil, []Lease{lease04("l1", Light, InVM, young, 4*gib, gib/2)},
			4 * gib, Light, InVM, 1, false, KindMem, "vm mem: 11.6 GiB in use", false},
		{"ramp over: the same lease counts as measured",
			nil, []Lease{lease04("l1", Light, InVM, old, 4*gib, gib/2)},
			4 * gib, Light, InVM, 1, true, "", "", false},
		{"ramp: a young lease above its ask adds nothing extra",
			nil, []Lease{lease04("l1", Light, InVM, young, gib, 3*gib)},
			4 * gib, Light, InVM, 1, true, "", "", false},

		// The heavy lane (§4.8.3): its width bounds heavy jobs only.
		{"a heavy job waits while the heavy slot is held", nil, []Lease{lease04("h1", Heavy, InVM, old, gib, gib)},
			gib, Heavy, InVM, 1, false, KindLane, HeavyQueuedPrefix + "alpha e2e @ 3f1c2ab (40s)", false},
		{"a light job never waits for the heavy slot", nil, []Lease{lease04("h1", Heavy, InVM, old, gib, gib)},
			gib, Light, InVM, 1, true, "", "", false},
		{"a light lease leaves the heavy slot free", nil, []Lease{lease04("l1", Light, InVM, old, gib, gib)},
			gib, Heavy, InVM, 1, true, "", "", false},
		{"a native heavy lease holds the slot too", nil, []Lease{lease04("h1", Heavy, OnHost, old, gib, gib)},
			gib, Heavy, InVM, 1, false, KindLane, HeavyQueuedPrefix, false},
		{"width 2 admits a second heavy job", nil, []Lease{lease04("h1", Heavy, InVM, old, gib, gib)},
			gib, Heavy, InVM, 2, true, "", "", false},
		{"width 0 reads as 1", nil, []Lease{lease04("h1", Heavy, InVM, old, gib, gib)},
			gib, Heavy, InVM, 0, false, KindLane, HeavyQueuedPrefix, false},

		// Blocks that do not depend on the ask.
		{"pressure level 2 does not block", func(s *Sample) { s.MemPressure = 2 }, nil, gib, Light, InVM, 1, true, "", "", false},
		{"pressure level 4 blocks", func(s *Sample) { s.MemPressure = 4 }, nil, gib, Light, InVM, 1, false,
			KindPressure, "host memory pressure", false},
		{"pressure blocks even a job too big for the ceiling", func(s *Sample) { s.MemPressure = 4 }, nil, 16 * gib, Light, InVM, 1, false,
			KindPressure, "host memory pressure", false},
		{"heavy swap-out blocks", func(s *Sample) { s.SwapOutBytesPerSec = 200 << 20 }, nil, gib, Light, InVM, 1, false,
			KindSwap, "host swap", false},
		{"no host capacity reading", func(s *Sample) { s.HostCap = Pool{} }, nil, gib, Light, InVM, 1, false,
			KindNoReading, "no capacity reading", false},
		{"no VM capacity reading blocks a container job", func(s *Sample) { s.VMCap = Pool{} }, nil, gib, Light, InVM, 1, false,
			KindNoReading, "no capacity reading", false},
		{"no VM capacity reading does not block a native job", func(s *Sample) { s.VMCap = Pool{} }, nil, gib, Light, OnHost, 1, true, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base()
			if tc.mut != nil {
				tc.mut(&s)
			}
			d := Admission(s, tc.leases, tc.mem, tc.lane, tc.place, 85, tc.width, t0)
			if d.OK != tc.wantOK {
				t.Fatalf("OK = %v (%s: %q), want %v", d.OK, d.Kind, d.Why, tc.wantOK)
			}
			if d.Kind != tc.wantKind {
				t.Errorf("Kind = %q, want %q (%s)", d.Kind, tc.wantKind, d.Why)
			}
			if tc.wantWhy == "" && d.Why != "" {
				t.Errorf("Why = %q, want none", d.Why)
			}
			if tc.wantWhy != "" && !strings.Contains(d.Why, tc.wantWhy) {
				t.Errorf("Why = %q, want it to contain %q", d.Why, tc.wantWhy)
			}
			if d.OtherBelowMem != tc.wantOther {
				t.Errorf("OtherBelowMem = %v, want %v", d.OtherBelowMem, tc.wantOther)
			}
			if d.Grant != (Pool{}) || d.Floor != 0 || d.Fit != 0 || d.OtherBelowFloor {
				t.Errorf("memory admission set a CPU grant or floor: %+v", d)
			}
		})
	}
}

// A heavy container job gets the quota at the ceiling (design §4.8.4); nothing else does. Every heavy job's lease
// shows older readers the cap as its CPU (LegacyCPU), native or not: with no VM reading, the host's CPUs.
func TestAdmissionQuota(t *testing.T) {
	for _, tc := range []struct {
		name         string
		lane         Lane
		place        Place
		vmCPUs       float64
		ceiling      float64
		want, legacy float64
	}{
		{"heavy container, 12 CPUs at 85%", Heavy, InVM, 12, 85, 10.2, 10.2},
		{"heavy container, whole VM at 100%", Heavy, InVM, 12, 100, 12, 12},
		{"heavy container, 1 CPU at 85%", Heavy, InVM, 1, 85, 0.85, 0.85},
		{"heavy container, rounded down to 0.01 core", Heavy, InVM, 7, 85, 5.95, 5.95},
		{"heavy container, 3 CPUs at 77%", Heavy, InVM, 3, 77, 2.31, 2.31},
		{"heavy native run: no container, no quota, the cap for older readers", Heavy, OnHost, 12, 85, 0, 10.2},
		{"heavy native run, no VM reading: the host's cap", Heavy, OnHost, 0, 85, 0, 10.2},
		{"light container: no quota", Light, InVM, 12, 85, 0, 0},
		{"light native run: no quota", Light, OnHost, 12, 85, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base()
			s.VMCap.CPU = tc.vmCPUs
			if tc.vmCPUs == 0 {
				s.VMCap = Pool{}
			}
			d := Admission(s, nil, gib, tc.lane, tc.place, tc.ceiling, 1, t0)
			if !d.OK || d.Quota != tc.want || d.LegacyCPU != tc.legacy {
				t.Errorf("OK %v, Quota = %v, LegacyCPU = %v, want %v and %v (%s)", d.OK, d.Quota, d.LegacyCPU, tc.want, tc.legacy, d.Why)
			}
		})
	}
}

// Review Focus 9: heavy jobs reach their memory peak late. A heavy lease counts at max(measured, memory ask) for its
// whole life, so a light job that fits beside what a 10-minute-old heavy job measures, but not beside its ask, waits.
// The same figures on a light lease admit it: past the ramp a light lease counts as measured.
func TestHeavyLeaseHoldsItsMemoryAskForLife(t *testing.T) {
	s := base()
	s.VM.Mem = 6*gib + gib + gib/2 // 6 GiB of other containers and the lease's 1.5 GiB
	tenMin := t0.Add(-10 * time.Minute)
	heavy := lease04("h1", Heavy, InVM, tenMin, 6*gib, gib+gib/2)
	light := lease04("l1", Light, InVM, tenMin, 6*gib, gib+gib/2)

	d := Admission(s, []Lease{heavy}, 5*gib, Light, InVM, 85, 1, t0)
	if d.OK || d.Kind != KindMem {
		t.Fatalf("beside a heavy lease measured at 1.5 GiB with a 6 GiB ask: OK %v %s %q, want a memory wait", d.OK, d.Kind, d.Why)
	}
	if want := "vm mem: 12.0 GiB in use + 5.0 GiB wanted is over the 85% ceiling (14.9 GiB)"; d.Why != want {
		t.Errorf("Why = %q, want %q", d.Why, want)
	}
	if d := Admission(s, []Lease{light}, 5*gib, Light, InVM, 85, 1, t0); !d.OK {
		t.Errorf("beside a light lease past its ramp measured at 1.5 GiB: %s %q, want admitted", d.Kind, d.Why)
	}
}

func TestHeavyLaneWidth(t *testing.T) {
	now := t0
	first := lease04("h1", Heavy, InVM, now.Add(-2*time.Minute-10*time.Second), gib, gib)
	d := Admission(base(), []Lease{first}, gib, Heavy, InVM, 85, 1, now)
	if d.OK || d.Kind != KindLane {
		t.Fatalf("width 1: a second heavy job: OK %v %s %q, want a lane wait", d.OK, d.Kind, d.Why)
	}
	if want := "queued for the heavy lane behind alpha e2e @ 3f1c2ab (2m10s)"; d.Why != want {
		t.Errorf("Why = %q, want %q", d.Why, want)
	}
	if d := Admission(base(), []Lease{first}, gib, Heavy, InVM, 85, 2, now); !d.OK {
		t.Errorf("width 2: the second heavy job must start: %s %q", d.Kind, d.Why)
	}
	second := lease04("h2", Heavy, InVM, now.Add(-time.Minute), gib, gib)
	second.Repo, second.Job, second.Sha = "beta", "unit", "9a8b7c6d5e"
	d = Admission(base(), []Lease{second, first}, gib, Heavy, InVM, 85, 2, now)
	if d.OK || d.Kind != KindLane || !strings.HasPrefix(d.Why, HeavyQueuedPrefix+"alpha e2e @ 3f1c2ab (") {
		t.Errorf("width 2 with two held: OK %v %s %q, want a lane wait naming the oldest holder", d.OK, d.Kind, d.Why)
	}
}
