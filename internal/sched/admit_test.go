package sched

import (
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
	return Lease{ID: "l1", Repo: "gamma", Sha: "3f1c2ab", Job: "e2e", Place: place, Ask: weight, Grant: weight, Weight: weight, Admitted: admitted, Measured: measured}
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
