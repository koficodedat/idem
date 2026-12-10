package report

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/metrics"
)

// Hub is the hub's part of the report (plan 7.4): how long runs took from the hub accepting them to a verdict, what
// the hub did with the rest, and how good the waits it showed were. It reads the hub's own lines (KindHubRun); the
// repo's job figures above it are unchanged.
type Hub struct {
	Repos []HubRepo `json:"repos"`
}

// HubRepo is one repository's runs through the hub.
type HubRepo struct {
	Name string `json:"name"`
	// Runs is every run the hub decided in the period. Superseded and Cancelled ended on purpose; NotTested got no
	// verdict (not tested, or a precondition error).
	Runs       int `json:"runs"`
	Superseded int `json:"superseded"`
	Cancelled  int `json:"cancelled"`
	NotTested  int `json:"notTested"`
	// RequeueRate is the share of runs that were requeued at least once.
	RequeueRate float64 `json:"requeueRate"`
	// VerdictP50S and VerdictP90S are the seconds from the hub accepting a run to its verdict, over the runs that got one
	// (a pass or a failure).
	VerdictP50S float64 `json:"verdictP50S"`
	VerdictP90S float64 `json:"verdictP90S"`
	// ETARuns is how many of those runs had a wait shown. ETAErrorP50 and ETAErrorP90 are the median and p90 of the
	// time it really took, from when the hub first said it, over what the hub said: 1 is right, 2 is twice as long. 0
	// without such runs.
	ETARuns     int     `json:"etaRuns"`
	ETAErrorP50 float64 `json:"etaErrorP50,omitempty"`
	ETAErrorP90 float64 `json:"etaErrorP90,omitempty"`
}

// buildHub folds the hub's lines. It is nil when there are none.
func buildHub(lines []metrics.Line, since time.Time) *Hub {
	by := map[string][]metrics.Line{}
	for _, l := range lines {
		if l.Kind == metrics.KindHubRun && !l.At.Before(since) {
			by[l.Repo] = append(by[l.Repo], l)
		}
	}
	if len(by) == 0 {
		return nil
	}
	var names []string
	for n := range by {
		names = append(names, n)
	}
	sort.Strings(names)
	h := &Hub{}
	for _, n := range names {
		h.Repos = append(h.Repos, hubRepo(n, by[n]))
	}
	return h
}

func hubRepo(name string, ls []metrics.Line) HubRepo {
	rp := HubRepo{Name: name, Runs: len(ls)}
	var verdicts, errs []float64
	requeued := 0
	for _, l := range ls {
		if l.Attempt > 0 {
			requeued++
		}
		switch l.Outcome {
		case "superseded":
			rp.Superseded++
		case "cancelled":
			rp.Cancelled++
		case "not-tested", "error":
			rp.NotTested++
		case "pass", "failure":
			verdicts = append(verdicts, float64(l.DurMs)/1000)
			if l.ETAMs > 0 && l.ETAActualMs > 0 { // from when the wait was shown, not from the accept
				errs = append(errs, float64(l.ETAActualMs)/float64(l.ETAMs))
			}
		}
	}
	rp.RequeueRate = float64(requeued) / float64(len(ls))
	rp.VerdictP50S, rp.VerdictP90S = percentile(verdicts, 50), percentile(verdicts, 90)
	rp.ETARuns = len(errs)
	rp.ETAErrorP50, rp.ETAErrorP90 = percentile(errs, 50), percentile(errs, 90)
	return rp
}

// text writes the hub section.
func (h *Hub) text(b *strings.Builder) {
	for _, rp := range h.Repos {
		fmt.Fprintf(b, "\nhub · %s · %d runs · verdict p50 %s p90 %s · %d superseded%s",
			rp.Name, rp.Runs, seconds(rp.VerdictP50S), seconds(rp.VerdictP90S), rp.Superseded, hubNotes(rp))
		b.WriteString("\n")
		if rp.ETARuns > 0 {
			fmt.Fprintf(b, "  eta error (actual / predicted) p50 %.2f p90 %.2f over %d runs\n", rp.ETAErrorP50, rp.ETAErrorP90, rp.ETARuns)
		} else {
			b.WriteString("  eta error: no run had a wait shown and a verdict yet\n")
		}
	}
}

func hubNotes(rp HubRepo) string {
	var s string
	if rp.Cancelled > 0 {
		s += fmt.Sprintf(" · %d cancelled", rp.Cancelled)
	}
	if rp.NotTested > 0 {
		s += fmt.Sprintf(" · %d not tested", rp.NotTested)
	}
	if rp.RequeueRate > 0 {
		s += " · requeued " + pct(rp.RequeueRate)
	}
	return s
}

// seconds renders seconds as a short duration: 45s, 12m, 1h20m.
func seconds(s float64) string {
	d := time.Duration(s * float64(time.Second)).Round(time.Second)
	switch {
	case d < time.Minute:
		return d.String()
	case d < time.Hour:
		return fmt.Sprintf("%dm", int((d+30*time.Second)/time.Minute))
	}
	m := int((d + 30*time.Second) / time.Minute)
	if m%60 == 0 {
		return fmt.Sprintf("%dh", m/60)
	}
	return fmt.Sprintf("%dh%dm", m/60, m%60)
}
