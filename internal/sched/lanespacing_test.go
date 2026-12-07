package sched

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// Design §4.8.3: the light lane's admissions are 1 s apart, the heavy lane's 3 s. A light head waits only what is
// left of the light spacing after the last light admission.
func TestLightAdmissionsAreSpacedLessThanHeavy(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Spacing, s.LightSpacing = 0, 0 // the defaults
	ok := func(Sample, []Lease) Decision { return Decision{OK: true} }
	ctx := context.Background()
	a, _ := s.TicketFor(ctx, holder("r1", "alpha", "unit"), InVM, Light, gib)
	h, w, err := s.try(ctx, a, InVM, Pool{Mem: gib}, ok)
	if err != nil || h == nil {
		t.Fatalf("the first light job waited: %q %v", w.why, err)
	}
	defer h.Release()
	b, _ := s.TicketFor(ctx, holder("r2", "beta", "unit"), InVM, Light, gib)
	_, w, err = s.try(ctx, b, InVM, Pool{Mem: gib}, ok)
	if err != nil {
		t.Fatal(err)
	}
	b.Cancel()
	if w.key != "spacing" || w.pace > DefaultLightSpacing+5*time.Millisecond || !strings.Contains(w.why, "1s apart") {
		t.Errorf("the second light job waits %s (%q, key %q), want at most the 1 s light spacing", w.pace, w.why, w.key)
	}
	c, _ := s.TicketFor(ctx, holder("r3", "gamma", "e2e"), InVM, Heavy, gib)
	h, w, err = s.try(ctx, c, InVM, Pool{Mem: gib}, ok)
	if err != nil || h == nil {
		t.Fatalf("the heavy job waited for a light admission: %q %v", w.why, err)
	}
	defer h.Release()
	d, _ := s.TicketFor(ctx, holder("r4", "delta", "e2e"), InVM, Heavy, gib)
	_, w, err = s.try(ctx, d, InVM, Pool{Mem: gib}, ok)
	if err != nil {
		t.Fatal(err)
	}
	d.Cancel()
	if w.key != "spacing" || w.pace < DefaultSpacing-time.Second || !strings.Contains(w.why, "3s apart") {
		t.Errorf("the second heavy job waits %s (%q, key %q), want the 3 s heavy spacing", w.pace, w.why, w.key)
	}
}

// Each lane spaces its own admissions: an admission in one lane holds back nothing in the other, so a stream of light
// admissions can never starve a heavy head of its spacing, nor the other way round.
func TestAnAdmissionInOneLaneDoesNotSpaceTheOther(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Spacing, s.LightSpacing = time.Hour, time.Hour
	ok := func(Sample, []Lease) Decision { return Decision{OK: true} }
	ctx := context.Background()
	heavy, _ := s.TicketFor(ctx, holder("r1", "alpha", "e2e"), InVM, Heavy, gib)
	h, w, err := s.try(ctx, heavy, InVM, Pool{Mem: gib}, ok)
	if err != nil || h == nil {
		t.Fatalf("the heavy job waited: %q %v", w.why, err)
	}
	defer h.Release()
	light, _ := s.TicketFor(ctx, holder("r2", "beta", "unit"), InVM, Light, gib)
	h, w, err = s.try(ctx, light, InVM, Pool{Mem: gib}, ok)
	if err != nil || h == nil {
		t.Fatalf("the light job waited for the heavy admission: %q %v", w.why, err)
	}
	defer h.Release()
	// And the other way round, on a fresh store: a light admission first.
	s.Dir = t.TempDir()
	light, _ = s.TicketFor(ctx, holder("r3", "beta", "unit"), InVM, Light, gib)
	if h, w, err = s.try(ctx, light, InVM, Pool{Mem: gib}, ok); err != nil || h == nil {
		t.Fatalf("the light job waited: %q %v", w.why, err)
	}
	defer h.Release()
	heavy, _ = s.TicketFor(ctx, holder("r4", "alpha", "e2e"), InVM, Heavy, gib)
	if h, w, err = s.try(ctx, heavy, InVM, Pool{Mem: gib}, ok); err != nil || h == nil {
		t.Fatalf("the heavy job waited for the light admission: %q %v", w.why, err)
	}
	defer h.Release()
}

// The light lane is never spaced wider than the heavy lane: a store with a shorter Spacing (tests, a machine that sets
// one) spaces light admissions by it too.
func TestLightSpacingIsNeverWiderThanHeavy(t *testing.T) {
	s := Store{Spacing: 100 * time.Millisecond}
	if got := s.spacing(Light); got != 100*time.Millisecond {
		t.Errorf("light spacing %s under a 100ms heavy spacing", got)
	}
	s = Store{}
	if got, want := s.spacing(Light), DefaultLightSpacing; got != want {
		t.Errorf("light spacing %s, want %s", got, want)
	}
	if got, want := s.spacing(Heavy), DefaultSpacing; got != want {
		t.Errorf("heavy spacing %s, want %s", got, want)
	}
}

// A lane stamp dated in the future (the wall clock stepped back after an admission) holds the lane back no longer than
// one spacing: the waiter treats the spacing as passed, and the next admission stamps the lane anew.
func TestALaneStampInTheFutureHoldsNothingBack(t *testing.T) {
	s := fastStore(t.TempDir())
	s.Spacing, s.LightSpacing = 0, 0 // the defaults
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(s.laneAdmitPath(Light), []byte("x")); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(s.laneAdmitPath(Light), later, later); err != nil {
		t.Fatal(err)
	}
	tk, _ := s.TicketFor(context.Background(), holder("r1", "alpha", "unit"), InVM, Light, gib)
	h, w, err := s.try(context.Background(), tk, InVM, Pool{Mem: gib}, func(Sample, []Lease) Decision { return Decision{OK: true} })
	if err != nil {
		t.Fatal(err)
	}
	if h == nil {
		tk.Cancel()
		t.Fatalf("the light head waits %s (%q) behind a stamp an hour ahead", w.pace, w.why)
	}
	h.Release()
	if st, err := os.Stat(s.laneAdmitPath(Light)); err != nil || st.ModTime().After(time.Now().Add(time.Minute)) {
		t.Errorf("the admission did not stamp the lane anew: %v %v", st.ModTime(), err)
	}
}

// Every admission, in either lane, still stamps last-admit: an idem 0.3 on the machine spaces its own admissions from
// it (design §4.8.1, mixed versions).
func TestEveryAdmissionStampsLastAdmitForOlderIdem(t *testing.T) {
	for _, lane := range []Lane{Light, Heavy} {
		s := fastStore(t.TempDir())
		tk, _ := s.TicketFor(context.Background(), holder("r1", "alpha", "unit"), InVM, lane, gib)
		h, w, err := s.try(context.Background(), tk, InVM, Pool{Mem: gib}, func(Sample, []Lease) Decision { return Decision{OK: true} })
		if err != nil || h == nil {
			t.Fatalf("%s: not admitted: %q %v", lane, w.why, err)
		}
		h.Release()
		st, err := os.Stat(s.lastAdmitPath())
		if err != nil || time.Since(st.ModTime()) > time.Minute {
			t.Errorf("%s admission: last-admit %v %v", lane, st, err)
		}
	}
}
