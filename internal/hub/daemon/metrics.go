package daemon

import (
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/policy"
	"github.com/koficodedat/idem/internal/metrics"
)

// historyWindow is how much of the metrics log the expected wait reads.
const historyWindow = 30 * 24 * time.Hour

// hubRunLine is the metrics line of a run the hub just decided (plan 7.4): the numbers `idem report` prints for the
// hub, measured from the hub accepting the run (the figure the wait is compared with, from when it was shown).
func hubRunLine(r api.Run, version string) metrics.Line {
	l := metrics.Line{
		V: metrics.Version, At: r.Ended, Kind: metrics.KindHubRun, Repo: r.Repo.Name, Sha: r.Sha, Run: r.ID, Idem: version,
		Mode: "hub", Outcome: string(r.Outcome), Class: string(r.Class), Attempt: r.Attempt, ETAMs: r.ETAMs,
		DurMs: r.Ended.Sub(r.Submitted).Milliseconds(),
	}
	if l.Class == "" {
		l.Class = string(api.ClassNormal)
	}
	if !r.Started.IsZero() {
		l.QueueMs = r.Started.Sub(r.Submitted).Milliseconds()
	}
	if r.ETAMs > 0 && !r.ETAAt.IsZero() { // the forecast is for the time from when it was shown
		l.ETAActualMs = r.Ended.Sub(r.ETAAt).Milliseconds()
	}
	return l
}

// settings are the engine's knobs: hub.yml's, and the machine's heavy lane. The lane is the user config's, the one the
// scheduler's store reads: as wide as heavy-lane says. It is there in every scheduler mode, off included: the hub queues
// by the heavy lane and memory whatever the user's scheduler says (hub plan 4.6); `scheduler:` only sets container
// limits.
func (o Options) settings() policy.Settings {
	s := o.Config.Settings()
	s.HeavyLane = o.HeavyLane
	return s
}

// onEnded writes the run's line. A log that cannot be written never stops a run.
func (o Options) onEnded() func(api.Run) {
	if o.MetricsDir == "" {
		return nil
	}
	return func(r api.Run) {
		_ = metrics.Append(o.MetricsDir, hubRunLine(r, o.Version), r.Ended)
	}
}

// history reads the metrics log for the expected wait. A hub with no metrics directory never knows a wait.
func (o Options) history(now func() time.Time) func() policy.History {
	if o.MetricsDir == "" {
		return nil
	}
	return func() policy.History {
		lines, _ := metrics.Read(o.MetricsDir, now().Add(-historyWindow))
		return policy.NewHistory(lines)
	}
}
