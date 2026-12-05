// Package plan orders a config's jobs into a run (design §3): non-live jobs as dependency waves, then each live
// job alone. It decides order only; the runner decides concurrency within a wave.
package plan

import (
	"fmt"
	"slices"

	"github.com/koficodedat/idem/internal/config"
)

// Mode is what a run must prove.
type Mode int

const (
	// Full runs every job (or the requested ones and their needs).
	Full Mode = iota
	// Reuse runs only live jobs and the non-live jobs they need: the reproducible part is already proven
	// by a pass record (design §6.3).
	Reuse
)

// Plan is the order of a run.
type Plan struct {
	// Phases run in order. Jobs within a phase may run concurrently. Non-live waves come first, then one
	// phase per live job.
	Phases [][]string
	// Partial is true when only some jobs were requested: such a run never posts and never counts as the
	// latest full run (design §6.4).
	Partial bool
	needs   map[string][]string
}

// Build orders the jobs of c for mode. only, when non-empty, limits the run to those jobs and their needs.
func Build(c *config.Config, mode Mode, only []string) (*Plan, error) {
	for _, name := range only {
		if _, ok := c.Jobs[name]; !ok {
			return nil, fmt.Errorf("unknown job %q", name)
		}
	}
	var roots []string
	switch {
	case len(only) > 0:
		roots = only
	case mode == Reuse:
		for _, n := range c.JobOrder {
			if c.Jobs[n].Live {
				roots = append(roots, n)
			}
		}
	default:
		for _, n := range c.JobOrder {
			if !c.Jobs[n].PostDeploy { // post-deploy jobs run only when a target or the user names them
				roots = append(roots, n)
			}
		}
	}
	selected := closure(c, roots)

	p := &Plan{Partial: len(only) > 0, needs: map[string][]string{}}
	level := map[string]int{}
	var depth func(string) int
	depth = func(n string) int {
		if l, ok := level[n]; ok {
			return l
		}
		l := 0
		for _, d := range c.Jobs[n].Needs {
			if !c.Jobs[d].Live { // live needs of live jobs are ordered by the live phases themselves
				l = max(l, depth(d)+1)
			}
		}
		level[n] = l
		return l
	}
	var live []string
	for _, n := range c.JobOrder { // file order inside each phase
		if !selected[n] {
			continue
		}
		p.needs[n] = c.Jobs[n].Needs
		if c.Jobs[n].Live {
			live = append(live, n)
			continue
		}
		l := depth(n)
		for len(p.Phases) <= l {
			p.Phases = append(p.Phases, nil)
		}
		p.Phases[l] = append(p.Phases[l], n)
	}
	p.Phases = slices.DeleteFunc(p.Phases, func(ph []string) bool { return len(ph) == 0 })
	for _, n := range orderLive(c, live) {
		p.Phases = append(p.Phases, []string{n})
	}
	return p, nil
}

// orderLive keeps file order but puts a live job after any live job it needs.
func orderLive(c *config.Config, live []string) []string {
	var out []string
	done := map[string]bool{}
	var add func(string)
	add = func(n string) {
		if done[n] {
			return
		}
		done[n] = true
		for _, d := range c.Jobs[n].Needs {
			if c.Jobs[d].Live && slices.Contains(live, d) {
				add(d)
			}
		}
		out = append(out, n)
	}
	for _, n := range live {
		add(n)
	}
	return out
}

func closure(c *config.Config, roots []string) map[string]bool {
	seen := map[string]bool{}
	var walk func(string)
	walk = func(n string) {
		if seen[n] {
			return
		}
		seen[n] = true
		for _, d := range c.Jobs[n].Needs {
			walk(d)
		}
	}
	for _, r := range roots {
		walk(r)
	}
	return seen
}

// Jobs lists every job of the plan in run order.
func (p *Plan) Jobs() []string {
	var out []string
	for _, ph := range p.Phases {
		out = append(out, ph...)
	}
	return out
}

// Skipped returns the jobs of the plan that transitively need failed, in run order.
func (p *Plan) Skipped(failed string) []string {
	var out []string
	bad := map[string]bool{failed: true}
	for _, n := range p.Jobs() {
		for _, d := range p.needs[n] {
			if bad[d] {
				bad[n] = true
				out = append(out, n)
				break
			}
		}
	}
	return out
}
