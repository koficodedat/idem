package daemon

import (
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/metrics"
)

var at0 = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

func TestHubRunLineHoldsWhatTheReportReads(t *testing.T) {
	r := api.Run{
		ID: "r-1", Repo: api.RepoRef{Name: "alpha"}, Sha: "abc1234", Class: api.ClassHeld, Outcome: api.OutcomePass,
		Submitted: at0, Started: at0.Add(90 * time.Second), Ended: at0.Add(12 * time.Minute), Attempt: 1,
		ETAMs: (10 * time.Minute).Milliseconds(), ETAAt: at0,
	}
	l := hubRunLine(r, "0.6.0")
	if l.Kind != metrics.KindHubRun || l.Repo != "alpha" || l.Run != "r-1" || l.Sha != "abc1234" || l.Idem != "0.6.0" || l.Mode != "hub" {
		t.Errorf("identity: %+v", l)
	}
	if l.Outcome != "pass" || l.Class != "held" || l.Attempt != 1 || l.ETAMs != 600000 {
		t.Errorf("figures: %+v", l)
	}
	if l.DurMs != (12*time.Minute).Milliseconds() || l.QueueMs != (90*time.Second).Milliseconds() || !l.At.Equal(r.Ended) {
		t.Errorf("times: dur %d queue %d at %v", l.DurMs, l.QueueMs, l.At)
	}
}

func TestHubRunLineOfARunThatNeverStarted(t *testing.T) {
	r := api.Run{ID: "r-2", Repo: api.RepoRef{Name: "alpha"}, Outcome: api.OutcomeSuperseded, Submitted: at0, Ended: at0.Add(time.Minute)}
	l := hubRunLine(r, "0.6.0")
	if l.QueueMs != 0 || l.DurMs != time.Minute.Milliseconds() || l.Class != "normal" {
		t.Errorf("%+v", l)
	}
}

// A run's line reaches the metrics log when the hub decides it, and only then.
func TestAnEndedRunWritesItsLineToTheMetricsLog(t *testing.T) {
	h := newHub(t)
	h.o.MetricsDir = t.TempDir()
	h.worker.On(shaA, hubtest.Pass("ok"))
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	ls, err := metrics.Read(h.o.MetricsDir, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var hub []metrics.Line
	for _, l := range ls {
		if l.Kind == metrics.KindHubRun {
			hub = append(hub, l)
		}
	}
	if len(hub) != 1 || hub[0].Run != run.ID || hub[0].Outcome != "pass" || hub[0].Repo != "alpha" || hub[0].Idem != "0.5.0" {
		t.Errorf("hub lines: %+v", hub)
	}
}
