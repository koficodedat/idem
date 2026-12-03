package sched

import (
	"strings"
	"testing"
	"time"
)

const gib = int64(1) << 30

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// base is the owner's Mac near idle (testdata/darwin-arm64-idle-*): 12 cores and 32 GiB, a Docker VM with 12 CPUs
// and 17.5 GiB that already holds one unrelated container (0.4 core, 8 GiB), and kernel memory-pressure level 2.
// At the 85% ceiling the limits are: host 10.2 cores / 27.2 GiB, VM 10.2 cores / 14.9 GiB.
func base() Sample {
	return Sample{
		At:          t0,
		Host:        Pool{CPU: 3.9, Mem: 21 * gib},
		HostCap:     Pool{CPU: 12, Mem: 32 * gib},
		VM:          Pool{CPU: 0.4, Mem: 8*gib + gib/8},
		VMCap:       Pool{CPU: 12, Mem: 17*gib + gib/2},
		VMHost:      Pool{CPU: 0.6, Mem: 2*gib + gib/2},
		MemPressure: 2,
	}
}

func lease(admitted time.Time, weight, measured Pool, place Place) Lease {
	return Lease{ID: "l1", Repo: "puhls", Sha: "3f1c2ab", Job: "e2e", Place: place, Weight: weight, Admitted: admitted, Measured: measured}
}

func TestOther(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mut          func(*Sample)
		leases       []Lease
		wantH, wantV Pool
	}{
		{"no leases: the VM's own footprint is not host other", nil, nil,
			Pool{CPU: 3.3, Mem: 21*gib - 2*gib - gib/2}, Pool{CPU: 0.4, Mem: 8*gib + gib/8}},
		{"a container lease is subtracted from the VM only",
			nil, []Lease{lease(t0.Add(-time.Minute), Pool{4, 4 * gib}, Pool{CPU: 0.3, Mem: gib}, InVM)},
			Pool{CPU: 3.3, Mem: 21*gib - 2*gib - gib/2}, Pool{CPU: 0.1, Mem: 7*gib + gib/8}},
		{"a native lease is subtracted from the host only",
			nil, []Lease{lease(t0.Add(-time.Minute), Pool{2, 2 * gib}, Pool{CPU: 1.5, Mem: gib}, OnHost)},
			Pool{CPU: 1.8, Mem: 21*gib - 2*gib - gib/2 - gib}, Pool{CPU: 0.4, Mem: 8*gib + gib/8}},
		{"never negative", nil,
			[]Lease{lease(t0.Add(-time.Minute), Pool{4, 4 * gib}, Pool{CPU: 5, Mem: 20 * gib}, InVM)},
			Pool{CPU: 3.3, Mem: 21*gib - 2*gib - gib/2}, Pool{}},
		{"ramp does not change other: only what is measured is subtracted", nil,
			[]Lease{lease(t0.Add(-5*time.Second), Pool{8, 8 * gib}, Pool{CPU: 0.1, Mem: gib / 2}, InVM)},
			Pool{CPU: 3.3, Mem: 21*gib - 2*gib - gib/2}, Pool{CPU: 0.3, Mem: 7*gib + gib/8 + gib/2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base()
			if tc.mut != nil {
				tc.mut(&s)
			}
			h, v := Other(s, tc.leases)
			if !near(h, tc.wantH) || !near(v, tc.wantV) {
				t.Errorf("Other = host %+v vm %+v, want host %+v vm %+v", h, v, tc.wantH, tc.wantV)
			}
		})
	}
}

func near(a, b Pool) bool {
	d := a.CPU - b.CPU
	return d > -1e-9 && d < 1e-9 && a.Mem == b.Mem
}

func TestDecide(t *testing.T) {
	young := t0.Add(-10 * time.Second) // inside the 30 s ramp
	old := t0.Add(-40 * time.Second)   // past it
	for _, tc := range []struct {
		name    string
		mut     func(*Sample)
		leases  []Lease
		want    Pool
		place   Place
		ceiling float64
		wantOK  bool
		wantWhy string // substring of the reason ("" for none expected)
	}{
		{"empty machine fits", nil, nil, Pool{4, 4 * gib}, InVM, 85, true, ""},
		{"the unrelated container leaves room for 4 GiB", nil, nil, Pool{1, 4 * gib}, InVM, 85, true, ""},
		{"the unrelated container's 8 GiB leaves too little for 8 GiB more",
			nil, nil, Pool{1, 8 * gib}, InVM, 85, false, "vm mem"},
		{"vm cpu full", func(s *Sample) { s.VM.CPU = 8 }, nil, Pool{4, gib}, InVM, 85, false, "vm cpu"},
		{"host cpu full", func(s *Sample) { s.Host.CPU = 9 }, nil, Pool{2, gib}, InVM, 85, false, "host cpu"},
		{"host memory low on free pages", func(s *Sample) { s.Host.Mem = 26 * gib }, nil, Pool{1, 2 * gib}, InVM, 85, false, "host mem"},
		{"a native job ignores a full VM", func(s *Sample) { s.VM.CPU = 11 }, nil, Pool{2, gib}, OnHost, 85, true, ""},
		{"a native job still needs host room", func(s *Sample) { s.Host.CPU = 10 }, nil, Pool{2, gib}, OnHost, 85, false, "host cpu"},
		{"kernel pressure level 2 does not block", func(s *Sample) { s.MemPressure = 2 }, nil, Pool{1, gib}, InVM, 85, true, ""},
		{"kernel pressure level 4 blocks", func(s *Sample) { s.MemPressure = 4 }, nil, Pool{1, gib}, InVM, 85, false, "host memory pressure"},
		{"heavy swap-out blocks", func(s *Sample) { s.SwapOutBytesPerSec = 200 << 20 }, nil, Pool{1, gib}, InVM, 85, false, "host swap"},
		{"ramp: a young lease's weight counts before its load shows",
			func(s *Sample) { s.VM.CPU = 3; s.Host.CPU = 3 },
			[]Lease{lease(young, Pool{4, 4 * gib}, Pool{CPU: 0.5, Mem: gib / 2}, InVM)},
			Pool{4, gib}, InVM, 85, false, "vm cpu"},
		{"ramp over: the same lease counts only what it measures",
			func(s *Sample) { s.VM.CPU = 3; s.Host.CPU = 3 },
			[]Lease{lease(old, Pool{4, 4 * gib}, Pool{CPU: 0.5, Mem: gib / 2}, InVM)},
			Pool{4, gib}, InVM, 85, true, ""},
		{"a lease above its weight during ramp adds nothing extra",
			func(s *Sample) { s.VM.CPU = 3; s.Host.CPU = 3 },
			[]Lease{lease(young, Pool{1, gib}, Pool{CPU: 3, Mem: 2 * gib}, InVM)},
			Pool{4, gib}, InVM, 85, true, ""},
		{"oversized job alone is admitted and says so", nil, nil, Pool{11, gib}, InVM, 85, true, "exceeds the ceiling"},
		{"oversized job waits while any lease is held", nil,
			[]Lease{lease(old, Pool{1, gib}, Pool{CPU: 0.2, Mem: gib / 4}, InVM)},
			Pool{11, gib}, InVM, 85, false, "vm cpu"},
		{"oversized job is still blocked by critical pressure",
			func(s *Sample) { s.MemPressure = 4 }, nil, Pool{11, gib}, InVM, 85, false, "host memory pressure"},
		{"ceiling 100 allows filling the pool", func(s *Sample) { s.VM.CPU = 8 }, nil, Pool{4, gib}, InVM, 100, true, ""},
		{"no capacity reading", func(s *Sample) { s.HostCap = Pool{} }, nil, Pool{1, gib}, InVM, 85, false, "no capacity reading"},
		{"no VM capacity reading blocks a container job", func(s *Sample) { s.VMCap = Pool{} }, nil, Pool{1, gib}, InVM, 85, false, "no capacity reading"},
		{"no VM capacity reading does not block a native job", func(s *Sample) { s.VMCap = Pool{} }, nil, Pool{1, gib}, OnHost, 85, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base()
			if tc.mut != nil {
				tc.mut(&s)
			}
			ok, why := Decide(s, tc.leases, tc.want, tc.place, tc.ceiling, t0)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v (%q), want %v", ok, why, tc.wantOK)
			}
			if tc.wantWhy != "" && !strings.Contains(why, tc.wantWhy) {
				t.Errorf("why = %q, want containing %q", why, tc.wantWhy)
			}
			if tc.wantWhy == "" && why != "" {
				t.Errorf("why = %q, want empty for an admission", why)
			}
		})
	}
}
