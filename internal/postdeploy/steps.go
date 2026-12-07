package postdeploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/sched"
)

// step runs step i. nil means it passed.
func (a *attempt) step(ctx context.Context, i int, s config.TargetStep) *verdict {
	switch s.Kind {
	case config.KindWait:
		return a.wait(ctx, i, s.Wait)
	case config.KindMatch:
		return a.match(ctx, i, s.Match)
	case config.KindJobs:
		return a.jobs(ctx, i, s.Jobs)
	case config.KindRun:
		return a.run(ctx, i, s.Run)
	}
	v := notTested(fmt.Sprintf("unknown step %q", s.Kind))
	return &v
}

// stepName is a short name for a step in the log and the run record.
func stepName(s config.TargetStep) string {
	switch s.Kind {
	case config.KindWait:
		switch w := s.Wait; {
		case w.Workflow != "":
			return "workflow " + w.Workflow
		case w.Comment != "":
			return "comment"
		case w.URL != "":
			return "url"
		}
	case config.KindMatch:
		var kinds []string
		if s.Match.Entry != nil {
			kinds = append(kinds, "entry")
		}
		if s.Match.Health != nil {
			kinds = append(kinds, "health")
		}
		if s.Match.Run != "" {
			kinds = append(kinds, "run")
		}
		return strings.Join(kinds, "+")
	case config.KindJobs:
		return strings.Join(s.Jobs, ",")
	}
	return "run"
}

// scriptName is the name a run line of step i passes to RunScript: one per step, so a retried check reuses it
// (the session adds a suffix to each repeat) and a step's containers are easy to tell apart.
func scriptName(prefix string, i int) string { return fmt.Sprintf("%s-%d", prefix, i+1) }

// stopped turns an error that ended a step into a verdict: the scheduler refused (exit 3), the target timed out
// (with what the step last saw), the caller cancelled, or what failed.
func (a *attempt) stopped(ctx context.Context, err error, what, last string) *verdict {
	var v verdict
	switch {
	case load.IsRefusal(err):
		v = busy(err)
	case ctx.Err() != nil && errors.Is(context.Cause(ctx), ErrTargetTimeout):
		v = notTested(fmt.Sprintf("target timeout (%s)", a.timeout))
		if last != "" {
			v.reason += ", " + last
		}
	case ctx.Err() != nil:
		v = notTested("cancelled")
		v.detail = fmt.Sprintf("cancelled: %v", context.Cause(ctx))
	case what != "":
		v = notTested(what + ": " + err.Error())
	default:
		v = notTested(err.Error())
	}
	return &v
}

func (a *attempt) wait(ctx context.Context, i int, w *config.Wait) *verdict {
	p := a.in.Poll
	p.Every = pollEvery
	var err error
	last, skipped := "", ""
	switch {
	case w.Workflow != "":
		p.Every = workflowEvery
		err = WaitWorkflow(ctx, a.in.API, p, a.in.Subject, w.Workflow)
	case w.Comment != "":
		skipped, err = WaitComment(ctx, a.in.API, p, a.in.Subject, w.Comment, w.Author)
	case w.URL != "":
		h := &lastAnswer{Hosted: a.in.Hosted}
		err = WaitURL(ctx, h, p, w.URL)
		if h.seen != "" {
			last = "last answer " + h.seen
		}
	default:
		name := scriptName("wait", i)
		var lastTry *runner.JobResult
		defer func() { showTry(a.in.Jobs, lastTry) }()
		err = until(ctx, p, func(ctx context.Context) (bool, error) {
			r := a.in.Jobs.RunScriptPoll(ctx, name, w.Run)
			lastTry = &r
			if r.Fatal != nil {
				return false, fatal{r.Fatal}
			}
			if !r.OK {
				last = "last try " + tryReason(r)
			}
			return r.OK, nil
		})
	}
	if err == nil {
		return nil
	}
	v := a.stopped(ctx, err, "", last)
	if skipped != "" {
		// A login is someone else's text: it goes to the person, never into the status.
		if v.detail == "" {
			v.detail = v.reason
		}
		v.detail += "; " + skipped
	}
	return v
}

// tryReason is why a polled attempt did not pass, without its own "not tested" and what follows it: an attempt the
// hang rule or its timeout stopped says so, and the step's verdict says not tested once.
func tryReason(r runner.JobResult) string {
	s, _, _ := strings.Cut(r.Reason, ", not tested")
	return reasonOr(s)
}

// showTry shows the attempt that ended a polled step, if any ran.
func showTry(j Jobber, r *runner.JobResult) {
	if r != nil {
		j.ShowScript(*r)
	}
}

// lastAnswer keeps what the last GET answered; WaitURL itself keeps polling past errors.
type lastAnswer struct {
	Hosted
	seen string
}

func (h *lastAnswer) Get(ctx context.Context, u string) (int, []byte, error) {
	code, body, err := h.Hosted.Get(ctx, u)
	switch {
	case err == nil:
		h.seen = fmt.Sprintf("HTTP %d", code)
	case ctx.Err() == nil:
		h.seen = quote(err.Error())
	}
	return code, body, err
}

// match polls until every kind of m holds. Its reason is what it last saw.
func (a *attempt) match(ctx context.Context, i int, m *config.Match) *verdict {
	p := a.in.Poll
	p.Every = pollEvery
	ms := &matchState{}
	defer func() { showTry(a.in.Jobs, ms.try) }()
	last := ""
	err := until(ctx, p, func(ctx context.Context) (bool, error) {
		msg, err := a.matchOnce(ctx, i, m, ms)
		if err != nil {
			return false, err
		}
		last = msg
		return msg == "", nil
	})
	if err == nil {
		return nil
	}
	if last != "" && !load.IsRefusal(err) && errors.Is(context.Cause(ctx), ErrTargetTimeout) {
		v := notTested(fmt.Sprintf("%s; target timeout (%s)", last, a.timeout))
		if a.in.Subject.On == "push" {
			v.detail = v.reason + ". Under on: push this can mean a newer commit deployed meanwhile"
		}
		return &v
	}
	return a.stopped(ctx, err, "match", "")
}

// matchState holds the workspace file, read once per match step.
type matchState struct {
	local []byte
	read  bool
	try   *runner.JobResult // the last run attempt, shown when the step ends
}

// matchOnce checks each kind of m in turn. It returns what the first that does not hold saw, "" when all hold, and
// an error only when polling cannot help.
func (a *attempt) matchOnce(ctx context.Context, i int, m *config.Match, ms *matchState) (string, error) {
	ms.try = nil // a run attempt from an earlier poll must not outlive this one
	if m.Entry != nil {
		if !ms.read {
			b, err := a.in.Jobs.ReadFile(ctx, m.Entry.File)
			if err != nil {
				if ctx.Err() != nil {
					return "", err
				}
				return "", fatal{fmt.Errorf("entry: %w", err)}
			}
			// This commit's file never changes: a pattern that finds nothing in it never will.
			if ok, msg := CheckEntry(b, b, m.Entry.Pattern); !ok {
				return "", fatal{fmt.Errorf("entry: %s: %s", m.Entry.File, msg)}
			}
			ms.local, ms.read = b, true
		}
		body, msg := a.fetch(ctx, hostedURL(a.url, "/"), "/")
		if msg != "" {
			return msg, nil
		}
		if ok, msg := CheckEntry(ms.local, body, m.Entry.Pattern); !ok {
			return msg, nil
		}
	}
	if m.Health != nil {
		body, msg := a.fetch(ctx, hostedURL(a.url, m.Health.Path), m.Health.Path)
		if msg != "" {
			return msg, nil
		}
		field := m.Health.Field
		if field == "" {
			field = config.DefaultHealthField
		}
		if ok, msg := CheckHealth(body, field, m.Health.Expect, a.in.Subject.Sha); !ok {
			return msg, nil
		}
	}
	if m.Run != "" {
		r := a.in.Jobs.RunScriptPoll(ctx, scriptName("match", i), m.Run)
		ms.try = &r
		if r.Fatal != nil {
			return "", fatal{r.Fatal}
		}
		if !r.OK {
			return "match run: " + tryReason(r), nil
		}
	}
	return "", nil
}

// hostedURL puts path (which starts with "/") at the end of the target URL's path, before its query; the target's
// fragment is dropped. It is plain string work, never URL resolution, so the host stays the target's even when
// path starts with "//".
func hostedURL(target, path string) string {
	u, _, _ := strings.Cut(target, "#")
	u, query, _ := strings.Cut(u, "?")
	p, frag, hasFrag := strings.Cut(path, "#")
	out := strings.TrimSuffix(u, "/") + p
	if query != "" {
		sep := "?"
		if strings.Contains(p, "?") {
			sep = "&"
		}
		out += sep + query
	}
	if hasFrag {
		out += "#" + frag
	}
	return out
}

// fetch GETs u. A message says why there is no body to check.
func (a *attempt) fetch(ctx context.Context, u, path string) ([]byte, string) {
	code, body, err := a.in.Hosted.Get(ctx, u)
	switch {
	case err != nil:
		return nil, fmt.Sprintf("hosted %s: %s", path, quote(err.Error()))
	case code < 200 || code > 299:
		return nil, fmt.Sprintf("hosted %s answered HTTP %d", path, code)
	}
	return body, ""
}

// jobs runs a jobs step. A failure before the gate point says nothing about the site: error, not failure.
func (a *attempt) jobs(ctx context.Context, i int, names []string) *verdict {
	res, err := a.in.Jobs.RunJobs(ctx, names) // res may be nil when err is set
	what := "jobs " + strings.Join(names, ",")
	if f := fatalOf(res); f != nil {
		return a.stopped(ctx, f, what, "")
	}
	// The queue limit ended the step after a job had failed (design §4.8.5): that job's failure, not machine busy.
	afterFailure := res != nil && errors.Is(err, runner.ErrQueueAfterFailure)
	switch {
	case afterFailure:
	case err != nil:
		return a.stopped(ctx, err, what, "")
	case ctx.Err() != nil:
		return a.stopped(ctx, ctx.Err(), what, "")
	case res == nil:
		v := notTested(what + ": no result")
		return &v
	case res.OK:
		return nil
	}
	// After the gate point only a job the step named, and that ran, says something about the site. One it pulled
	// in through needs (an install or build), or one idem could not run, does not: error, like before the gate.
	if i >= a.gate {
		if tested := failedTests(res, names); len(tested) > 0 {
			return &verdict{exit: 1, state: "failure", failed: tested}
		}
	}
	all := slices.Concat(res.Jobs, res.Live)
	// A memory kill with the scheduler on, and no job that failed by itself: machine busy, not tested, before the gate
	// point or after it (design §4.8.6, §4.9).
	if k := memoryKilled(all); k != nil && !slices.ContainsFunc(all, failedByItself) {
		v := killedVerdict(*k)
		return &v
	}
	if notRun := couldNotRun(res); len(notRun) > 0 {
		v := notTested(clip(strings.Join(notRun, ", "), maxFailedNames) + " could not run")
		v.detail = v.reason + ": " + firstReason(res)
		return &v
	}
	// A job its own timeout stopped, or one with the network on that hung, and no job that failed by itself: too slow
	// on this machine, or no progress, not tested (design §4.9, §7.1). Never a failure, before the gate point or after
	// it.
	if !slices.ContainsFunc(all, failed) {
		var order []string
		for _, j := range all {
			order = append(order, j.Name)
		}
		var se *runner.SlowError
		if errors.As(res.Untested(order), &se) {
			v := slowVerdict(se)
			return &v
		}
	}
	// Only jobs that never started (the run ended while they waited): say so, never name them as failed.
	if names, why := didNotStart(res); len(names) > 0 && !slices.ContainsFunc(all, failed) {
		v := notTested(clip(strings.Join(names, ", "), maxFailedNames) + " did not start")
		v.detail = v.reason + ": " + why
		return &v
	}
	v := notTested(clip(strings.Join(failedJobs(res, names), ", "), maxFailedNames) + " failed")
	return &v
}

// maxFailedNames bounds the job names in the reason of a job the step did not name.
const maxFailedNames = 80

// failedTests names the jobs of names that ran and failed by themselves, in the result's order.
func failedTests(res *runner.Result, names []string) []string {
	var out []string
	for _, j := range slices.Concat(res.Jobs, res.Live) {
		if failedByItself(j) && !j.NotTested && slices.Contains(names, j.Name) {
			out = append(out, j.Name)
		}
	}
	return out
}

// failed reports whether j failed (runner.JobResult.Failure): by itself, or killed for memory. A job that never
// started, that a queue limit after a failure cancelled while it worked, or that its timeout stopped, did not.
func failed(j runner.JobResult) bool { return j.Failure() }

// failedByItself reports whether j's own step failed, or it hung with the network off (sched.Judge). A memory kill
// with the scheduler on is not: a target posts it as machine busy (design §4.9).
func failedByItself(j runner.JobResult) bool { return failed(j) && !resourceKill(j) }

// resourceKill reports whether j was killed for memory with the scheduler on. Off is as before §4.8: a failure.
func resourceKill(j runner.JobResult) bool {
	return j.Mode != "off" && j.Verdict() == sched.VerdictResource
}

// memoryKilled is the first job of all killed for memory with the scheduler on, nil when none was. A skipped or
// cancelled job is not one.
func memoryKilled(all []runner.JobResult) *runner.JobResult {
	for i := range all {
		if resourceKill(all[i]) && !all[i].Skipped && !all[i].Cancelled {
			return &all[i]
		}
	}
	return nil
}

// killedVerdict is a step whose job was killed for memory and none failed by itself: error, not tested, exit 3, as the
// scheduler's refusal (design §4.9). In observe the container has no memory limit, so the Docker VM ran out.
func killedVerdict(j runner.JobResult) verdict {
	return verdict{exit: 3, state: "error", reason: "machine busy", detail: "machine busy: " + j.Name + ": " + reasonOr(j.Reason)}
}

// couldNotRun names the jobs idem could not run (no log file, Docker or idem failing: runner.JobResult.IdemFailed),
// and nil when any job failed by itself. A job that never started (the run ended while it waited) or that a queue
// limit after a failure cancelled is neither: it is left out.
func couldNotRun(res *runner.Result) []string {
	var out []string
	for _, j := range slices.Concat(res.Jobs, res.Live) {
		switch {
		case failed(j) && !j.NotTested:
			return nil
		case failed(j), j.IdemFailed():
			out = append(out, j.Name)
		}
	}
	return out
}

// firstReason is why the first job couldNotRun names did not run. A job that never started or was cancelled gives
// no reason for the failure.
func firstReason(res *runner.Result) string {
	for _, j := range slices.Concat(res.Jobs, res.Live) {
		if (failed(j) && j.NotTested) || j.IdemFailed() {
			return reasonOr(j.Reason)
		}
	}
	return reasonOr("")
}

// didNotStart names the jobs that never started, and why the first did not.
func didNotStart(res *runner.Result) (names []string, why string) {
	for _, j := range slices.Concat(res.Jobs, res.Live) {
		if j.NotStarted {
			if len(names) == 0 {
				why = reasonOr(j.Reason)
			}
			names = append(names, j.Name)
		}
	}
	return names, why
}

// run runs a run step; it fails as "run".
func (a *attempt) run(ctx context.Context, i int, script string) *verdict {
	r := a.in.Jobs.RunScript(ctx, scriptName("run", i), script)
	switch {
	case r.Fatal != nil:
		return a.stopped(ctx, r.Fatal, "run", "")
	case ctx.Err() != nil:
		return a.stopped(ctx, ctx.Err(), "run", "")
	case r.OK:
		return nil
	case resourceKill(r):
		v := killedVerdict(r)
		return &v
	case r.Stop != "":
		// Its timeout stopped it, or it hung (a run step has the network on): too slow on this machine, or no
		// progress, not tested, before the gate point or after it.
		v := slowVerdict(&runner.SlowError{Jobs: []runner.JobResult{r}})
		return &v
	case r.NotTested:
		v := notTested(fmt.Sprintf("run step %d could not run: %s", i+1, reasonOr(r.Reason)))
		return &v
	}
	reason := fmt.Sprintf("run step %d failed: %s", i+1, reasonOr(r.Reason))
	if i < a.gate {
		v := notTested(reason)
		return &v
	}
	return &verdict{exit: 1, state: "failure", failed: []string{"run"}, detail: reason}
}

// fatalOf returns the first job's Fatal error: the scheduler's refusal or a repeated memory kill.
func fatalOf(res *runner.Result) error {
	if res == nil {
		return nil
	}
	for _, j := range slices.Concat(res.Jobs, res.Live) {
		if j.Fatal != nil {
			return j.Fatal
		}
	}
	return nil
}

// failedJobs names the jobs that finished and failed by themselves; when none did (all were skipped), the skipped
// ones; else names. A job killed for memory with the scheduler on is not named.
func failedJobs(res *runner.Result, names []string) []string {
	var bad, skipped []string
	for _, j := range slices.Concat(res.Jobs, res.Live) {
		switch {
		case j.OK:
		case j.Skipped:
			skipped = append(skipped, j.Name)
		case failedByItself(j):
			bad = append(bad, j.Name)
		}
	}
	if len(bad) == 0 {
		bad = skipped
	}
	if len(bad) == 0 {
		bad = slices.Clone(names)
	}
	return bad
}
