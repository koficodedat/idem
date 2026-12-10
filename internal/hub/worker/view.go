package worker

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/ui"
)

// progress is the run's ui.View: it turns what the runner reports into the hub's progress events instead of drawing
// on a terminal. The run's output stays in the job logs.
//
// The run moves from preparing to running when the first job starts, not when the run is set up: a job that waits
// for the machine is still preparing, and the status on GitHub says "queued" until then.
type progress struct {
	v     core.View
	now   func() time.Time
	begun time.Time

	mu      sync.Mutex
	total   int
	done    int
	started bool
	waits   map[string]string // job → the reason last reported, so a repeated note is told once
}

func newProgress(v core.View, now func() time.Time) *progress {
	return &progress{v: v, now: now, begun: now(), waits: map[string]string{}}
}

// planned returns the callback for app.RunOptions.Planned: it learns how many jobs the run has to do. A run that
// reuses a pass does only the live jobs.
func (p *progress) planned(c *config.Config) func(reuse bool) {
	return func(reuse bool) {
		mode := plan.Full
		if reuse {
			mode = plan.Reuse
		}
		n := 0
		if pl, err := plan.Build(c, mode, nil); err == nil {
			n = len(pl.Jobs())
		}
		p.mu.Lock()
		p.total = n
		p.mu.Unlock()
	}
}

func (p *progress) Header(line string) { p.v.Progress(line) }

func (p *progress) Started(job string) {
	p.mu.Lock()
	first := !p.started
	p.started = true
	done, total := p.done, p.total
	p.mu.Unlock()
	if first {
		p.v.Started()
	}
	if s, ok := p.v.(core.Staged); ok {
		s.Stage(done, total, job) // the hub's pending status names the job that began
	}
	p.say(job + " started")
}

func (p *progress) Waiting(job, why string) {
	p.mu.Lock()
	same := p.waits[job] == why
	p.waits[job] = why
	p.mu.Unlock()
	if !same {
		p.v.Progress("waiting · " + job + ": " + why)
	}
}

func (p *progress) Done(j ui.Job) {
	p.mu.Lock()
	p.done++
	p.mu.Unlock()
	p.say(j.Name + " " + verb(j) + " in " + roundSecond(j.Duration))
}

// verb says how a job ended, for a line of its own.
func verb(j ui.Job) string {
	switch {
	case j.Skipped:
		return "skipped"
	case j.Stopped:
		return "stopped"
	case j.OK:
		return "passed"
	}
	return "failed"
}

// Note passes on what the run says about itself. The owner's uncommitted files are not tested, and not the hub's
// business: that note is left out.
func (p *progress) Note(line string) {
	if strings.Contains(line, "uncommitted file(s) are not included") {
		return
	}
	p.v.Progress(line)
}

func (p *progress) Footer(line string) { p.v.Progress(line) }
func (p *progress) Close()             {}

// say writes "running <done>/<total> · <what> · <elapsed> in". Without a count (a skipped plan) it leaves that out.
func (p *progress) say(what string) {
	p.mu.Lock()
	done, total := p.done, p.total
	p.mu.Unlock()
	lead := "running"
	if total > 0 {
		lead += fmt.Sprintf(" %d/%d", done, total)
	}
	p.v.Progress(lead + " · " + what + " · " + roundSecond(p.now().Sub(p.begun)) + " in")
}

func roundSecond(d time.Duration) string { return d.Round(time.Second).String() }
