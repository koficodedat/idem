package sched

import "testing"

func TestClassify(t *testing.T) {
	for _, c := range []struct {
		name string
		f    Facts
		want string
	}{
		{"pass", Facts{OK: true}, OutcomePass},
		{"pass wins even if busy", Facts{OK: true, HostBusy: true}, OutcomePass},
		{"plain failure", Facts{}, OutcomeGate},
		{"failure on a busy host", Facts{HostBusy: true}, OutcomeLoadAffected},
		{"oom", Facts{ResourceExhausted: true}, OutcomeResource},
		{"oom on a busy host is still resource", Facts{ResourceExhausted: true, HostBusy: true}, OutcomeResource},
		{"deadline", Facts{DeadlineHit: true}, OutcomeCancelledDead},
		{"deadline on a busy host is still the deadline", Facts{DeadlineHit: true, HostBusy: true}, OutcomeCancelledDead},
		{"refused for room", Facts{Busy: true, HostBusy: true}, OutcomeBusy},
		{"not tested, after a memory kill on a busy host", Facts{NotTested: true, ResourceExhausted: true, HostBusy: true}, OutcomeNotTested},
		{"oom then deadline", Facts{ResourceExhausted: true, DeadlineHit: true}, OutcomeResource},
	} {
		if got := Classify(c.f); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}
