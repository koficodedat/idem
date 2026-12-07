package postdeploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/status"
)

// Jobber runs a target's jobs and scripts in its one workspace. *runner.Session satisfies it.
type Jobber interface {
	RunJobs(ctx context.Context, names []string) (*runner.Result, error)
	RunScript(ctx context.Context, name, script string) runner.JobResult
	// RunScriptPoll is RunScript for a check that repeats: it shows nothing and leaves no containers. ShowScript
	// shows the attempt that ends the step.
	RunScriptPoll(ctx context.Context, name, script string) runner.JobResult
	ShowScript(r runner.JobResult)
	ReadFile(ctx context.Context, rel string) ([]byte, error)
}

// StepRec is one step of an attempt, for the run record: the step's kind, a short name, how long it took and
// whether it passed. Only the steps that ran are listed.
type StepRec struct {
	Kind, Name string
	Ms         int64
	OK         bool
}

// Input is one attempt at a target whose guards passed.
type Input struct {
	Target        *config.Target
	Name          string // the target's name, as in the status context idem/<name>
	Subject       Subject
	Tree, Version string // for the status description
	API           API
	Hosted        Hosted
	Jobs          Jobber
	Poll          Poll   // Sleep and Now; Every is set per step kind
	Clock         *Clock // the target's timeout; nil means a new one of Target.Timeout
	Guards        GuardInput
	Override      bool                           // --url: the url is already replaced; post nothing
	Post          func(state, desc string) error // posts idem/<name> (and the legacy context); nil when Override
	Out           io.Writer
}

// Outcome is how an attempt ended (design §4.9 Outcome and exit codes).
type Outcome struct {
	Exit int // 0 success, 1 failure, 2 not tested, 3 machine busy, too slow on this machine or no progress
	// State is the last status this attempt posted: success, failure or error, pending when the final post failed
	// or was superseded, "" when nothing was posted.
	State  string
	Desc   string   // the final description, also under --url where it is not posted
	Failed []string // failure only: the failed jobs, "run" for a run step
	Reason string   // for the person: why it did not pass, and any failed final post
	Steps  []StepRec
}

// Poll intervals (design §4.9).
const (
	workflowEvery = 10 * time.Second
	pollEvery     = 5 * time.Second
)

// ErrSuperseded is what Post returns, wrapped, for a final status it refused because a newer attempt on the same
// commit and target has posted pending since this one did. Nothing was posted.
var ErrSuperseded = errors.New("superseded by a newer attempt on this commit")

// verdict is how the steps ended, before the final post.
type verdict struct {
	exit   int
	state  string   // success, failure or error
	reason string   // error: the text after "not tested: "
	failed []string // failure
	detail string   // for the person when it says more than reason
}

func notTested(reason string) verdict { return verdict{exit: 2, state: "error", reason: reason} }

// slowVerdict is a step that a job's own timeout, or the hang rule with the network on, stopped, with no job failing
// by itself: error, not tested, exit 3, as a machine that stayed busy (design §4.9). A timeout says how fast the
// machine was: "too slow on this machine". A hang with the network on may be a wait on something outside: "no
// progress". With both, the timeout names it, as in the run's metrics stop (SlowError.Stop). Neither is a verdict on
// the site.
func slowVerdict(se *runner.SlowError) verdict {
	reason := "too slow on this machine"
	if se.Stop() == runner.StopNoProgress {
		reason = "no progress"
	}
	return verdict{exit: 3, state: "error", reason: reason, detail: se.Error()}
}

func busy(err error) verdict {
	return verdict{exit: 3, state: "error", reason: "machine busy", detail: "machine busy: " + err.Error()}
}

type attempt struct {
	in      Input
	now     func() time.Time
	out     io.Writer
	post    bool
	timeout time.Duration
	url     string // the target URL, expanded
	steps   []config.TargetStep
	gate    int // index of the last wait or match step
	recs    []StepRec
}

// Run runs a target whose guards passed: it posts pending, runs the steps in order, re-reads the ref and posts the
// outcome. Placeholders are expanded first; an error there posts nothing. The target's hint is printed on every
// non-zero exit. With Override, or with no Post, nothing is posted.
func Run(ctx context.Context, in Input) Outcome {
	if in.Name == "" {
		in.Name = in.Target.Name
	}
	a := &attempt{in: in, now: in.Poll.Now, out: in.Out, post: in.Post != nil && !in.Override}
	if a.now == nil {
		a.now = time.Now
	}
	if a.out == nil {
		a.out = io.Discard
	}
	if err := a.expand(); err != nil {
		return a.end(Outcome{Exit: 2, Reason: fmt.Sprintf("target %s: %v", in.Name, err)})
	}
	if a.post {
		desc := status.FormatTarget(status.Target{State: "pending", Tree: in.Tree, Name: in.Name})
		if err := in.Post("pending", desc); err != nil {
			return a.end(Outcome{Exit: 2, Reason: fmt.Sprintf("could not post pending, so nothing ran: %v", err)})
		}
	}
	clock := in.Clock
	if clock == nil {
		d := in.Target.Timeout
		if d <= 0 {
			d = config.DefaultTargetTimeout
		}
		clock = NewClock(d, nil)
	}
	a.timeout = clock.d
	start := a.now()
	sctx, cancel := clock.Context(ctx)
	defer cancel()
	v := a.runSteps(sctx)
	if v.exit <= 1 {
		// Both success and failure claim something about the site: only if the ref still names this commit.
		if err := Recheck(ctx, in.Guards, in.Subject); err != nil {
			v = recheckFailed(err)
		}
	}
	return a.finish(v, a.now().Sub(start))
}

// expand fills a.url and a.steps: the target URL, and the text of wait url and wait comment. Run lines are left
// as written ("${VAR}" is shell); they get the target env instead.
func (a *attempt) expand() error {
	s := a.in.Subject
	u, err := Expand(a.in.Target.URL, Vars{Sha: s.Sha, PR: s.PR})
	if err != nil {
		return fmt.Errorf("url: %w", err)
	}
	a.url = u
	v := Vars{URL: u, Sha: s.Sha, PR: s.PR}
	a.steps = make([]config.TargetStep, len(a.in.Target.Steps))
	for i, st := range a.in.Target.Steps {
		if st.Kind == config.KindWait || st.Kind == config.KindMatch {
			a.gate = i
		}
		if st.Kind == config.KindWait {
			w := *st.Wait
			if w.URL, err = Expand(w.URL, v); err != nil {
				return fmt.Errorf("step %d wait url: %w", i+1, err)
			}
			if w.Comment, err = Expand(w.Comment, v); err != nil {
				return fmt.Errorf("step %d wait comment: %w", i+1, err)
			}
			st.Wait = &w
		}
		a.steps[i] = st
	}
	return nil
}

// runSteps runs the steps in order and stops at the first that does not pass.
func (a *attempt) runSteps(ctx context.Context) verdict {
	for i, s := range a.steps {
		t0 := a.now()
		v := a.step(ctx, i, s)
		ok := v == nil
		ms := a.now().Sub(t0).Milliseconds()
		a.recs = append(a.recs, StepRec{Kind: string(s.Kind), Name: stepName(s), Ms: ms, OK: ok})
		result := "ok"
		if !ok {
			result = "failed: " + reasonOr(v.reason)
			if v.state == "failure" {
				result = "failed: " + strings.Join(v.failed, ",")
			}
		}
		_, _ = fmt.Fprintf(a.out, "post-deploy %s: step %d/%d %s %s: %s (%s)\n", a.in.Name, i+1, len(a.steps),
			s.Kind, stepName(s), result, time.Duration(ms)*time.Millisecond)
		if !ok {
			return *v
		}
	}
	return verdict{state: "success"}
}

func recheckFailed(err error) verdict {
	var ge *GuardError
	if errors.As(err, &ge) {
		v := notTested("the ref moved during the run")
		v.detail = ge.Msg
		return v
	}
	return notTested("could not re-read the ref: " + err.Error())
}

// finish posts the final status and builds the Outcome.
func (a *attempt) finish(v verdict, took time.Duration) Outcome {
	st := status.Target{State: v.state, Tree: a.in.Tree, Name: a.in.Name}
	switch v.state {
	case "success":
		st.Version, st.Seconds = a.in.Version, int(took.Round(time.Second)/time.Second)
	case "failure":
		st.Failed = v.failed
	default:
		st.Reason = reasonOr(v.reason)
	}
	o := Outcome{Exit: v.exit, Desc: status.FormatTarget(st), Failed: v.failed, Reason: v.detail, Steps: a.recs}
	switch {
	case o.Reason != "":
	case v.state == "error":
		o.Reason = st.Reason
	case v.state == "failure":
		o.Reason = strings.Join(v.failed, ", ") + " failed"
	}
	if a.post {
		err := a.in.Post(v.state, o.Desc)
		switch {
		case errors.Is(err, ErrSuperseded):
			// The newer attempt's pending stands and its result will follow: this one claims nothing (design §4.9).
			o.State = "pending"
			o.Exit = 2
			o.Reason = fmt.Sprintf("%s: this attempt's %s was not posted", ErrSuperseded, v.state)
		case err != nil:
			// The status stays pending, as when the pending post fails, and the attempt exits 2 whatever the
			// steps gave (design §4.9): an unposted result is no answer, and a trigger must try again.
			o.State = "pending"
			o.Exit = 2
			msg := clip(err.Error(), maxPostError)
			if v.exit == 0 {
				o.Reason = "all steps passed but the success status could not be posted, so it stays pending: " + msg
			} else {
				o.Reason = fmt.Sprintf("%s; the %s status could not be posted, so it stays pending: %s",
					reasonOr(o.Reason), v.state, msg)
			}
		default:
			o.State = v.state
		}
	}
	return a.end(o)
}

// end prints the reason and the target's hint on a non-zero exit.
func (a *attempt) end(o Outcome) Outcome {
	if o.Exit != 0 {
		_, _ = fmt.Fprintf(a.out, "post-deploy %s: %s\n", a.in.Name, reasonOr(o.Reason))
		if h := a.in.Target.Hint; h != "" {
			_, _ = fmt.Fprintf(a.out, "hint: %s\n", h)
		}
	} else if o.Reason != "" {
		_, _ = fmt.Fprintf(a.out, "post-deploy %s: %s\n", a.in.Name, o.Reason)
	}
	return o
}

// maxPostError bounds a failed post's error in Outcome.Reason.
const maxPostError = 200

// clip cuts s to n characters, with "…" when cut.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// reasonOr never lets an empty reason through: a description cannot carry one (design §7.1 grammar).
func reasonOr(s string) string {
	if strings.TrimSpace(s) == "" {
		return "no reason given"
	}
	return s
}
