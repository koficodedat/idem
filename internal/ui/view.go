// Package ui renders a run (design §5): one line per finished job, a spinner line for running jobs on a
// terminal, plain lines (no spinner, no colour) everywhere else.
package ui

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"golang.org/x/term"
)

// Job is a finished job as the view shows it.
type Job struct {
	Name     string
	OK       bool
	Skipped  bool
	Stopped  bool // the run ended before the job finished, and not by its failure: not started, cancelled, or a clock
	TooSlow  bool // a clock (its timeout, limits.run) stopped it: not tested, but it may be hung, so its log is shown
	Live     bool
	Duration time.Duration
	Reason   string   // why it failed or was skipped
	Detail   string   // e.g. "dist/ sha256:51e2…"
	LogTail  []string // last lines of the log, shown on failure
	LogPath  string
}

// View receives a run's events. Implementations are safe for concurrent use.
type View interface {
	Header(line string)
	Started(job string)
	Waiting(job, why string)
	Done(j Job)
	Note(line string)
	Footer(line string)
	Close()
}

// New returns a TTY view when w is a terminal (and NO_COLOR is unset for colour), else a plain view.
func New(w io.Writer) View {
	if f, ok := w.(*os.File); ok && term.IsTerminal(int(f.Fd())) && os.Getenv("TERM") != "dumb" {
		return newTTY(w, os.Getenv("NO_COLOR") == "")
	}
	return &Plain{W: w}
}

// Secs formats a duration like the run view: "14.2s".
func Secs(d time.Duration) string { return fmt.Sprintf("%.1fs", d.Seconds()) }

const nameWidth = 12

func jobLine(j Job, mark string) string {
	name := j.Name
	if len(name) < nameWidth {
		name += strings.Repeat(" ", nameWidth-len(name))
	}
	parts := []string{"  " + mark + " " + name}
	if j.Skipped {
		parts = append(parts, "  skipped")
	} else {
		parts = append(parts, fmt.Sprintf("%7s", Secs(j.Duration)))
	}
	if j.Live {
		parts = append(parts, "live")
	}
	if j.Detail != "" {
		parts = append(parts, j.Detail)
	}
	if j.Reason != "" {
		parts = append(parts, "("+j.Reason+")")
	}
	return strings.Join(parts, "  ")
}

func mark(j Job) string {
	switch {
	case j.Skipped:
		return "-"
	case j.Stopped:
		return "–"
	case j.OK:
		return "✓"
	default:
		return "✗"
	}
}

func failureBlock(j Job) []string {
	if j.OK || j.Skipped || (j.Stopped && !j.TooSlow) {
		return nil
	}
	var out []string
	for _, l := range j.LogTail {
		out = append(out, "    "+l)
	}
	if j.LogPath != "" {
		out = append(out, "    log: "+j.LogPath)
	}
	return out
}

// Plain writes one line per event: for hooks without a terminal, pipes and CI.
type Plain struct {
	W  io.Writer
	mu sync.Mutex
}

func (p *Plain) println(lines ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range lines {
		fmt.Fprintln(p.W, l)
	}
}

func (p *Plain) Header(line string)      { p.println(line) }
func (p *Plain) Started(string)          {}
func (p *Plain) Waiting(job, why string) { p.println("  · " + job + ": " + why) }
func (p *Plain) Done(j Job)              { p.println(append([]string{jobLine(j, mark(j))}, failureBlock(j)...)...) }
func (p *Plain) Note(line string)        { p.println(line) }
func (p *Plain) Footer(line string)      { p.println(line) }
func (p *Plain) Close()                  {}

// tty redraws a spinner line for running jobs beneath the finished ones.
type tty struct {
	w       io.Writer
	color   bool
	mu      sync.Mutex
	running map[string]time.Time
	waiting map[string]string
	frame   int
	drawn   bool
	stop    chan struct{}
	done    chan struct{}
}

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func newTTY(w io.Writer, color bool) *tty {
	t := &tty{w: w, color: color, running: map[string]time.Time{}, waiting: map[string]string{},
		stop: make(chan struct{}), done: make(chan struct{})}
	go t.loop()
	return t
}

func (t *tty) style(s string, c string, faint bool) string {
	if !t.color {
		return s
	}
	st := lipgloss.NewStyle()
	if c != "" {
		st = st.Foreground(lipgloss.Color(c))
	}
	return st.Faint(faint).Render(s)
}

func (t *tty) loop() {
	defer close(t.done)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-tick.C:
			t.mu.Lock()
			t.frame++
			t.redraw()
			t.mu.Unlock()
		}
	}
}

// redraw replaces the status line. Caller holds mu.
func (t *tty) redraw() {
	t.clear()
	if len(t.running)+len(t.waiting) == 0 {
		return
	}
	names := make([]string, 0, len(t.running))
	for n := range t.running {
		names = append(names, n)
	}
	sort.Strings(names)
	var parts []string
	for _, n := range names {
		parts = append(parts, n+" "+Secs(time.Since(t.running[n])))
	}
	waitNames := make([]string, 0, len(t.waiting))
	for n := range t.waiting {
		waitNames = append(waitNames, n)
	}
	sort.Strings(waitNames)
	for _, n := range waitNames {
		parts = append(parts, n+" "+t.waiting[n])
	}
	// One physical row only: \r and erase-line can't clear a wrapped line.
	text := truncate(strings.Join(parts, " · "), t.width()-5)
	fmt.Fprint(t.w, "  "+t.style(spinner[t.frame%len(spinner)], "6", false)+" "+t.style(text, "", true))
	t.drawn = true
}

func (t *tty) width() int {
	if f, ok := t.w.(*os.File); ok {
		if w, _, err := term.GetSize(int(f.Fd())); err == nil && w > 10 {
			return w
		}
	}
	return 80
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n < 2 {
		return ""
	}
	return string(r[:n-1]) + "…"
}

func (t *tty) clear() {
	if t.drawn {
		fmt.Fprint(t.w, "\r\033[2K")
		t.drawn = false
	}
}

func (t *tty) printAbove(lines ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clear()
	for _, l := range lines {
		fmt.Fprintln(t.w, l)
	}
	t.redraw()
}

func (t *tty) Header(line string) { t.printAbove(t.style(line, "", true)) }

func (t *tty) Started(job string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.waiting, job)
	t.running[job] = time.Now()
	t.redraw()
}

func (t *tty) Waiting(job, why string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.waiting[job] = why
	t.redraw()
}

func (t *tty) Done(j Job) {
	t.mu.Lock()
	delete(t.running, j.Name)
	delete(t.waiting, j.Name)
	t.mu.Unlock()
	m := mark(j)
	switch m {
	case "✓":
		m = t.style(m, "2", false)
	case "✗":
		m = t.style(m, "1", false)
	default:
		m = t.style(m, "", true)
	}
	lines := []string{jobLine(j, m)}
	for _, l := range failureBlock(j) {
		lines = append(lines, t.style(l, "", true))
	}
	t.printAbove(lines...)
}

func (t *tty) Note(line string)   { t.printAbove(line) }
func (t *tty) Footer(line string) { t.printAbove(line) }

func (t *tty) Close() {
	close(t.stop)
	<-t.done
	t.mu.Lock()
	t.clear()
	t.mu.Unlock()
}
