package sched

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// countingSample is a sampler that counts its calls and returns sm.
func countingSample(n *atomic.Int32, sm Sample) func(context.Context) (Sample, error) {
	return func(context.Context) (Sample, error) {
		n.Add(1)
		return sm, nil
	}
}

// marked is a sample a test can tell apart from any other by its load average.
func marked(load float64) Sample {
	s := base()
	s.Load1 = load
	return s
}

// Design §4.8.3: a waiter decides on the process's newest reading (the run's monitor samples every 5 s) while it is at
// most sampleFresh old, and takes no sample of its own.
func TestAFreshReadingIsReused(t *testing.T) {
	s := fastStore(t.TempDir())
	var n atomic.Int32
	s.Sample = countingSample(&n, marked(1))
	s.Readings = &Readings{}
	s.Readings.put(Reading{Sample: marked(7), At: time.Now()})
	tk, err := s.Ticket(context.Background(), holder("r1", "alpha", "unit"))
	if err != nil {
		t.Fatal(err)
	}
	var saw Sample
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{Mem: gib}, func(sm Sample, _ []Lease) Decision { saw = sm; return Decision{OK: true} }, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if n.Load() != 0 || saw.Load1 != 7 {
		t.Errorf("took %d samples and decided on load %.0f, want the kept reading (load 7) and no sample", n.Load(), saw.Load1)
	}
}

// A reading older than sampleFresh is not reused: the waiter samples the machine itself.
func TestAReadingOlderThanTheBoundIsNotReused(t *testing.T) {
	s := fastStore(t.TempDir())
	var n atomic.Int32
	s.Sample = countingSample(&n, marked(1))
	s.Readings = &Readings{}
	s.Readings.put(Reading{Sample: marked(7), At: time.Now().Add(-sampleFresh - time.Second)})
	tk, err := s.Ticket(context.Background(), holder("r1", "alpha", "unit"))
	if err != nil {
		t.Fatal(err)
	}
	var saw Sample
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{Mem: gib}, func(sm Sample, _ []Lease) Decision { saw = sm; return Decision{OK: true} }, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if n.Load() != 1 || saw.Load1 != 1 {
		t.Errorf("took %d samples and decided on load %.0f, want one sample of its own (load 1)", n.Load(), saw.Load1)
	}
}

// Each decision after a refusal reads the machine anew: a kept reading that the refused decision already read is not
// read again, so a waiter for memory sees memory freed since.
func TestARefusedDecisionIsNotRepeatedOnTheSameReading(t *testing.T) {
	s := fastStore(t.TempDir())
	var n atomic.Int32
	s.Sample = countingSample(&n, marked(1))
	s.Readings = &Readings{}
	s.Readings.put(Reading{Sample: marked(7), At: time.Now()})
	tk, err := s.Ticket(context.Background(), holder("r1", "alpha", "unit"))
	if err != nil {
		t.Fatal(err)
	}
	var saw []float64
	decide := func(sm Sample, _ []Lease) Decision {
		saw = append(saw, sm.Load1)
		if len(saw) == 1 {
			return Decision{Kind: KindMem, Why: "no room yet"}
		}
		return Decision{OK: true}
	}
	h, err := s.Admit(ctxT(t, 5*time.Second), tk, Pool{Mem: gib}, decide, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if len(saw) != 2 || saw[0] != 7 || saw[1] != 1 || n.Load() != 1 {
		t.Errorf("decisions read loads %v with %d samples, want [7 1]: the kept reading, then a sample of its own", saw, n.Load())
	}
}

// A reading holds what each lease measured before the machine was sampled, so a lease whose memory shows up while the
// sample runs still counts at its ask (as for a waiter's own sample, TestMeasurementDuringTheSampleDoesNotHideAYoungLease).
func TestAReadingKeepsWhatLeasesMeasuredBeforeIt(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Readings = &Readings{}
	a, err := s.RegisterLane(holder("r0", "gamma", "e2e"), InVM, Light, 20*gib, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	sm := Sample{HostCap: Pool{CPU: 12, Mem: 64 * gib}, VMCap: Pool{CPU: 12, Mem: 32 * gib}, Host: Pool{CPU: 1, Mem: 40 * gib}, VM: Pool{Mem: 12 * gib}}
	r, err := s.Read(context.Background(), func(context.Context) (Sample, error) {
		a.SetMeasured(Pool{Mem: 20 * gib}) // the lease's memory shows up while the machine is read
		return sm, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Before) != 1 || r.Before[0].Measured != (Pool{}) {
		t.Fatalf("the reading kept %+v, want lease a as measured before the sample", r.Before)
	}
	// Another job of the process decides on the kept reading: lease a counts at its 20 GiB ask, so 10 GiB more does
	// not fit in the VM's 85% (27.2 GiB) beside 12 GiB in use.
	var n atomic.Int32
	s.Sample = countingSample(&n, sm)
	tk, err := s.TicketFor(context.Background(), holder("r1", "delta", "unit"), InVM, Light, 10*gib)
	if err != nil {
		t.Fatal(err)
	}
	h, w, err := s.try(context.Background(), tk, InVM, Pool{Mem: 10 * gib}, admitBy(10*gib, Light, InVM))
	if err != nil {
		t.Fatal(err)
	}
	if h != nil {
		h.Release()
		t.Fatal("admitted while a young lease's 20 GiB are not in the reading")
	}
	if n.Load() != 0 || w.kind != KindMem {
		t.Errorf("took %d samples, waits for %q (%s); want the kept reading and a memory wait", n.Load(), w.kind, w.why)
	}
}

// Only a whole reading is kept: one with a part missing (Docker down) is not handed to other waiters.
func TestAPartialReadingIsNotKept(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Readings = &Readings{}
	if _, err := s.Read(context.Background(), func(context.Context) (Sample, error) { return base(), errors.New("docker: down") }); err == nil {
		t.Fatal("the reading lost its error")
	}
	if _, ok := s.Readings.newest(); ok {
		t.Error("a partial reading was kept")
	}
	if _, err := s.Read(context.Background(), func(context.Context) (Sample, error) { return base(), nil }); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Readings.newest(); !ok {
		t.Error("a whole reading was not kept")
	}
}

// Design §4.8.3: a burst of light admissions decided on one kept reading cannot overshoot the ceiling, whatever the
// spacing. Each decision runs under the admit lock and reads the lease files again, so every lease admitted after the
// reading counts at its full memory ask. Ten light jobs of 3 GiB in a row, no spacing, one reading: the VM has 17.5 GiB,
// 85% of it is 14.9 GiB and 8.1 GiB are in use, so exactly two fit (6 GiB), and no third (the host, 21 of 27.2 GiB,
// agrees).
func TestABurstOfLightAdmissionsOnOneReadingStaysUnderTheCeiling(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Sample = func(context.Context) (Sample, error) {
		t.Error("a waiter sampled the machine: the burst should decide on the kept reading")
		return base(), nil
	}
	s.Readings = &Readings{}
	sm := base()
	s.Readings.put(Reading{Sample: sm, At: time.Now()})
	const ask = 3 * gib
	admitted := 0
	for i := range 10 {
		tk, err := s.TicketFor(context.Background(), holder("r"+string(rune('a'+i)), "alpha", "unit"), InVM, Light, ask)
		if err != nil {
			t.Fatal(err)
		}
		h, w, err := s.try(context.Background(), tk, InVM, Pool{Mem: ask}, admitBy(ask, Light, InVM))
		if err != nil {
			t.Fatal(err)
		}
		if h == nil {
			tk.Cancel()
			if w.kind != KindMem {
				t.Errorf("job %d waits for %q (%s), want memory", i, w.kind, w.why)
			}
			continue
		}
		defer h.Release()
		admitted++
	}
	lim := float64(sm.VMCap.Mem) * 0.85
	if admitted != 2 || float64(sm.VM.Mem+int64(admitted)*ask) > lim {
		t.Errorf("admitted %d jobs of 3 GiB beside %.1f GiB in use under a %.1f GiB ceiling, want exactly 2",
			admitted, float64(sm.VM.Mem)/float64(gib), lim/float64(gib))
	}
}

// Design §4.8.3: the ramp is judged at the time the reading's sample started, not at the decision. A light lease
// asking 6 GiB that measured nothing yet is 22.5 s old when the kept reading's sample started (8 s ago) and 30.5 s
// old at the decision: the reading cannot show its memory, so it still counts at its ask, and a second 6 GiB light
// job does not fit beside it (8.1 + 6 + 6 GiB over the VM's 14.9 GiB ceiling). Judged at the decision it would count
// at nothing and the job would be admitted. A lease already 40 s old when the sample started counts as measured.
func TestTheRampIsJudgedAtTheReadingsTime(t *testing.T) {
	for _, c := range []struct {
		name  string
		age   time.Duration // the lease's age at the decision
		admit bool
	}{
		{"young at the sample's start", 30500 * time.Millisecond, false},
		{"past its ramp at the sample's start", 48 * time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := fastStore(t.TempDir())
			s.Sample = func(context.Context) (Sample, error) { t.Error("a waiter sampled the machine"); return base(), nil }
			s.Readings = &Readings{}
			l, err := s.RegisterLane(holder("r0", "gamma", "unit"), InVM, Light, 6*gib, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Release()
			now := time.Now()
			l.mu.Lock()
			l.rec.Lease.Admitted = now.Add(-c.age).UTC()
			l.mu.Unlock()
			l.write()
			sm := base()
			sm.At = now.Add(-8 * time.Second) // the sample started 8 s ago and ended 4.5 s ago
			s.Readings.put(Reading{Sample: sm, Before: []Lease{l.Lease()}, At: now.Add(-4500 * time.Millisecond)})
			tk, _ := s.TicketFor(context.Background(), holder("r1", "alpha", "unit"), InVM, Light, 6*gib)
			h, w, err := s.try(context.Background(), tk, InVM, Pool{Mem: 6 * gib}, admitBy(6*gib, Light, InVM))
			if err != nil {
				t.Fatal(err)
			}
			if h != nil {
				defer h.Release()
			} else {
				defer tk.Cancel()
			}
			if (h != nil) != c.admit {
				t.Errorf("admitted %v (%s), want %v", h != nil, w.why, c.admit)
			}
		})
	}
}
