package page

import (
	"bytes"
	"html/template"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/runlog"
	"github.com/koficodedat/idem/internal/status"
)

const (
	recentRuns  = 10  // finished runs the queue page lists
	maxEvents   = 300 // lines of a run's progress the run page lists
	maxTails    = 6   // job logs one run page shows
	refreshSecs = 5
)

// runRow is one run in a table of the queue page.
type runRow struct {
	ID, Repo, Short, Branch, State, Class, Outcome string
	For                                            string // how long it has run, or waited
	Place, Expected                                string // queued runs only
	Ended                                          string // finished runs only
}

type indexData struct {
	Title                   string
	Running, Queued, Recent []runRow
	Outbox                  int
	Empty                   bool
	Refresh                 int
	Paused                  string // set while the hub starts no runs: how long, and why
}

func (p *page) index(w http.ResponseWriter) {
	now := p.o.Now()
	runs := p.o.Engine.Runs()
	queued, place, wait := p.o.Engine.Queue()
	health := p.o.Engine.Health()
	d := indexData{Title: "idem queue", Outbox: health.Outbox, Refresh: 10}
	if pz := health.Pause; pz != nil {
		d.Paused = "dispatch is paused for " + age(now, pz.Since) + ": " + pz.Text + ". Runs that wait start by themselves when it clears."
	}
	for _, r := range runs {
		if r.State.Active() {
			d.Running = append(d.Running, p.row(r, now, 0, 0, false))
		}
	}
	for i, r := range queued {
		n := i + 1
		if v := place[r.ID]; v > 0 {
			n = v // the hub counts the working runs that wait for the heavy lane
		}
		ms, known := wait[r.ID]
		row := p.row(r, now, n, ms, known)
		if health.Pause != nil {
			row.Expected = status.PausedText(health.Pause.Text) // a wait the hub knew before the pause means nothing now
		}
		d.Queued = append(d.Queued, row)
	}
	d.Recent = p.recent(runs, now)
	d.Empty = len(d.Running) == 0 && len(d.Queued) == 0
	p.render(w, indexTmpl, d)
}

// recent is the newest runs whose outcome is decided, newest first.
func (p *page) recent(runs []api.Run, now time.Time) []runRow {
	var done []api.Run
	for _, r := range runs {
		if r.Outcome != api.OutcomeNone {
			done = append(done, r)
		}
	}
	sort.SliceStable(done, func(i, j int) bool { return done[i].Ended.After(done[j].Ended) })
	if len(done) > recentRuns {
		done = done[:recentRuns]
	}
	var out []runRow
	for _, r := range done {
		out = append(out, p.row(r, now, 0, 0, false))
	}
	return out
}

func (p *page) row(r api.Run, now time.Time, place int, wait time.Duration, known bool) runRow {
	row := runRow{ID: r.ID, Repo: repoName(r), Short: short(r.Sha), Branch: branch(r), State: string(r.State),
		Class: string(r.Class), Outcome: string(r.Outcome)}
	switch {
	case r.State == api.StateQueued:
		row.For = age(now, r.Submitted)
		if place > 0 {
			row.Place = "#" + itoa(place)
		}
		row.Expected = "wait unknown"
		if known {
			row.Expected = "~" + status.Wait(wait)
		}
	case r.Outcome != api.OutcomeNone:
		row.Ended = p.clock(r.Ended)
	default:
		start := r.Started
		if start.IsZero() {
			start = r.Submitted
		}
		row.For = age(now, start)
	}
	return row
}

type jobRow struct {
	Name, State, Why, Started, Took string
}

type eventRow struct{ At, Text string }

type tailView struct{ Job, Text string }

type runData struct {
	runRow
	Title                     string
	Commit                    string // the full sha
	Detail, Reason            string
	Submitted, Started, Ended string
	Waited, Ran               string
	Jobs                      []jobRow
	Events                    []eventRow
	Tails                     []tailView
	Live                      bool // the outcome is not decided: the page reloads itself
	Refresh                   int
	NoLog                     bool // a job runs or failed but its log could not be read
	LogKiB                    int
	Waits                     string // a queued run's line while the hub starts no runs: "queued · Docker is not answering"
}

func (p *page) run(w http.ResponseWriter, id string) {
	r, ok := p.o.Engine.Get(id)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	now := p.o.Now()
	evs, _ := p.o.Engine.Events(id) // a log that cannot be read leaves the page without its timeline
	jobs := runlog.Jobs(evs)
	row := p.row(r, now, 0, 0, false)
	d := runData{runRow: row, Title: "idem " + row.Repo + " " + row.Short, Commit: r.Sha, Detail: r.Detail, Reason: r.Reason,
		Submitted: p.clock(r.Submitted), Started: p.clock(r.Started), Ended: p.clock(r.Ended),
		Live: r.Outcome == api.OutcomeNone, LogKiB: runlog.Limit / 1024}
	if d.Live {
		d.Refresh = refreshSecs
	}
	if pz := p.o.Engine.Health().Pause; pz != nil && r.State == api.StateQueued {
		d.Waits = status.PausedText(pz.Text)
	}
	if !r.Started.IsZero() {
		d.Waited = r.Started.Sub(r.Submitted).Round(time.Second).String()
		end := now
		if !r.Ended.IsZero() {
			end = r.Ended
		}
		d.Ran = end.Sub(r.Started).Round(time.Second).String()
	}
	for _, j := range jobs {
		jr := jobRow{Name: j.Name, State: j.State, Why: j.Why, Took: j.Took}
		if !j.Started.IsZero() {
			jr.Started = p.clock(j.Started)
		}
		d.Jobs = append(d.Jobs, jr)
	}
	d.Events = p.events(evs)
	d.Tails, d.NoLog = tails(r, jobs)
	p.render(w, runTmpl, d)
}

func (p *page) events(evs []api.Event) []eventRow {
	if len(evs) > maxEvents {
		evs = evs[len(evs)-maxEvents:]
	}
	var out []eventRow
	for _, ev := range evs {
		text := ev.Text
		if text == "" {
			text = string(ev.State)
		}
		if text != "" {
			out = append(out, eventRow{At: p.clock(ev.Time), Text: text})
		}
	}
	return out
}

// tails reads the end of the log of each job that runs or failed, up to maxTails. noLog says the run has such jobs
// but nothing could be read for them (the log directory is not known, or a log is not on disk yet).
func tails(r api.Run, jobs []runlog.Job) (out []tailView, noLog bool) {
	dir, ok := runlog.Dir(r)
	for _, j := range jobs {
		if j.State != runlog.StateRunning && j.State != runlog.StateFailed {
			continue
		}
		if !ok || len(out) >= maxTails {
			noLog = noLog || !ok
			continue
		}
		text, err := runlog.Tail(dir, j.Name, runlog.Limit)
		if err != nil {
			noLog = true
			continue
		}
		out = append(out, tailView{Job: j.Name, Text: text})
	}
	return out, noLog
}

// render writes the page whole or not at all: a template that fails gives a 500, not half a page.
func (p *page) render(w http.ResponseWriter, t *template.Template, data any) {
	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		http.Error(w, "the page could not be made", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b.Bytes())
}

// clock is a time of day in the page's zone, "-" for no time.
func (p *page) clock(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.In(p.o.Zone).Format("15:04:05")
}

// age is how long ago t was, to the second; a time in the future reads as 0s.
func age(now, t time.Time) string {
	d := now.Sub(t).Round(time.Second)
	if d < 0 || t.IsZero() {
		d = 0
	}
	return d.String()
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func branch(r api.Run) string {
	if b := r.Branch(); b != "" {
		return b
	}
	return r.Ref
}

func repoName(r api.Run) string {
	if r.Repo.Name != "" {
		return r.Repo.Name
	}
	return "-"
}

func itoa(n int) string { return strconv.Itoa(n) }
