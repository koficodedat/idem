package load

import (
	"context"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/userconfig"
)

// Design §4.8.6, condition 5: the hang rule counts only while the host's memory pressure is below critical and its
// swap-out within the admission gate. HostCalm says so from the monitor's last host sample; a missing or old sample
// is not calm, since the machine or idem may have stalled.
func TestHostCalm(t *testing.T) {
	swapping := idle()
	swapping.SwapOutBytesPerSec = sched.SwapBlockBytesPerSec + 1
	critical := idle()
	critical.MemPressure = sched.CriticalPressure
	unknown := idle()
	unknown.MemPressure = 0 // a partial reading: unknown, as admission reads it
	normal := idle()
	normal.MemPressure = 1
	for _, c := range []struct {
		name   string
		sample *sched.Sample // nil: no sample taken yet
		age    time.Duration
		want   bool
	}{
		{"calm", &normal, 0, true},
		{"warning pressure, as an idle Mac sits", ptr(idle()), 0, true},
		{"unknown pressure", &unknown, 0, true},
		{"critical pressure", &critical, 0, false},
		{"swap over the gate", &swapping, 0, false},
		{"no sample yet", nil, 0, false},
		{"a sample just inside the freshness bound", ptr(idle()), HostFresh, true},
		{"an old sample", ptr(idle()), HostFresh + time.Second, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			now := t0
			m := newMon(t, func(context.Context) (sched.Sample, error) { return *c.sample, nil }, nil)
			m.Now = func() time.Time { return now }
			if c.sample != nil {
				m.pollCtx = context.Background()
				m.pollOnce()
			}
			now = now.Add(c.age)
			if got := m.HostCalm(); got != c.want {
				t.Errorf("HostCalm %v, want %v", got, c.want)
			}
		})
	}
}

// With no sampler there is no host reading to wait for: calm. Off and nil monitors have no hang rule at all.
func TestHostCalmWithoutASampler(t *testing.T) {
	if !newMon(t, nil, nil).HostCalm() {
		t.Error("no sampler: not calm")
	}
	var m *Monitor
	if !m.HostCalm() {
		t.Error("nil monitor: not calm")
	}
	off := newMon(t, nil, nil)
	off.Mode = userconfig.Off
	if !off.HostCalm() {
		t.Error("off: not calm")
	}
}

func ptr[T any](v T) *T { return &v }
