// Package runner executes a plan (design §4): container mode in a fresh volume holding exactly the commit's tree,
// or native mode in the checkout.
package runner

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/imageinputs"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/ui"
	"github.com/koficodedat/idem/internal/userconfig"
	"github.com/koficodedat/idem/internal/version"
)

// LabelInputs is the image label naming the inputs hash it was built from (design §8).
const LabelInputs = "dev.idem.inputs"

// Errors a caller turns into specific messages.
var (
	ErrInputsChanged = errors.New("image inputs changed")
	ErrImageMissing  = errors.New("gate image not pulled")
	ErrNotPinned     = errors.New("image not pinned")
)

// PreconditionError is a run that could not start: nothing ran, so there is nothing to record or post (an
// unpinned image, no image for this platform, a missing image, changed inputs, Docker failing at setup).
type PreconditionError struct{ Err error }

func (e *PreconditionError) Error() string { return e.Err.Error() }
func (e *PreconditionError) Unwrap() error { return e.Err }

// IsPrecondition reports whether err means the run never started.
func IsPrecondition(err error) bool {
	var pe *PreconditionError
	return errors.As(err, &pe)
}

// Builtin runs a `uses:` step (idem/secrets). It writes to log and returns the exit code.
type Builtin func(ctx context.Context, step config.Step, log io.Writer) (int, error)

// Options configure a run.
type Options struct {
	Repo     *git.Repo
	Config   *config.Config
	Sha      string
	Tree     string
	Mode     plan.Mode
	Only     []string
	Native   bool
	Keep     bool
	Parallel int
	Docker   *docker.CLI
	View     ui.View
	RunID    string
	LockDir  string
	LogDir   string // this run's log directory
	Builtins map[string]Builtin
	Alive    lock.Alive // lock liveness (pid or running containers)
	// Platform is the daemon's platform ("linux/arm64"); found from Docker when empty.
	Platform string
	// CAFile is a private CA certificate on this machine (from the host's IDEM_CA), mounted read-only into jobs.
	// It is a machine setting, never read from the committed config: a PR must not choose host files to mount.
	CAFile string
	// Monitor is the machine scheduler's view of this run (design §4.8); nil, or mode off, means none.
	Monitor *load.Monitor
	// Env is a post-deploy target's env (design §4.9): above the config's env, below a job's and a step's. It never
	// replaces IDEM or IDEM_TREE. Ordinary runs leave it nil.
	Env map[string]string
	// Pause is called before every wait for an exclusive lock and every admission to the machine (even one that
	// turns out not to block); the func it returns is called when that wait ends, however it ends. A target uses it
	// to keep those waits out of its own clock. nil means none.
	Pause func() (resume func())
	// RunLimit replaces limits.run when positive. Negative means no run clock at all (a target has its own).
	RunLimit time.Duration

	abort func(error) // ends the run with a cause
	// ended reports whether the run has ended (its clock, a fatal job, Close); failures counts the jobs of the
	// session that finished and failed. nil means never and none.
	ended    func() bool
	cause    func() error // why the run ended, once ended reports true
	failures func() int
	// failing tells the session a job has failed as soon as its steps decide it, before idem has finished with the
	// job (artifacts, outputs, its lease): a queue limit that runs out meanwhile must already count it.
	failing func(job string)
	// hang replaces the hang watcher's poll, reads and clock in tests; the zero value is production's (design §4.8.6).
	hang hangHooks
	// running counts the steps the run's jobs are inside, for the hang rule (runningSteps). Open makes one per session;
	// nil counts nothing.
	running *runningSteps
}

// ErrRunDeadline is what errors.Is matches when limits.run ended the run.
var ErrRunDeadline = errors.New("run deadline")

type runDeadline struct{ limit time.Duration }

func (e runDeadline) Error() string        { return fmt.Sprintf("run exceeded %s", e.limit) }
func (e runDeadline) Is(target error) bool { return target == ErrRunDeadline }

// JobResult is one job's outcome.
type JobResult struct {
	Name     string
	Live     bool
	OK       bool
	Skipped  bool
	Duration time.Duration
	Reason   string
	Outputs  map[string]string
	LogPath  string
	// Resource says the job's container was killed for memory. Fatal ends the whole run: the machine stayed busy
	// past limits.queue (*load.BusyError), or a memory kill repeated (*load.ResourceError).
	Resource bool
	Fatal    error
	// NotTested says idem could not run or follow the job's command: no log file, a lock or queue error, Docker
	// failing to start a container, outputs it could not hash. Such a job tested nothing: since 0.4 it is not tested,
	// not failed, in every mode (sched.Judge), unless its own step had already failed.
	NotTested bool
	// NotStarted: the run ended while the job waited for a lock or the machine, or before its first step (design
	// §4.8.5). It implies NotTested. Cancelled: another job's queue limit ended the run, after a job had failed,
	// while this one worked. Neither is a failure of the job: Failed leaves both out. Enforce and observe only; off is
	// as before. Duration is then how long the job waited, and Waiting what for when the run ended: "the e2e lock, held
	// by beta e2e @ 3f1c2ab", "the heavy lane behind …" or "memory: …"; empty when it waited for nothing, or for
	// nothing it was told of.
	NotStarted bool
	Cancelled  bool
	Waiting    string
	// StartFailed: Docker could not start one of the job's containers (a *docker.StartError), in any mode. The step
	// never ran, so NotStarted and NotTested are set too, and the job is not a failure (design §7.1).
	StartFailed bool
	// Stop: a clock stopped the job while it worked and left it not tested (observe or enforce): StopTimeout (its own
	// timeout) or StopRunDeadline (limits.run). The machine's speed is not the code's verdict (design §7.1). Ran is
	// how long its steps ran, Usage the CPU it used then, and Limit the clock's limit: its timeout, or limits.run. Off
	// is as before: a clock stop there is a failure, and Stop stays empty.
	Stop  string
	Ran   time.Duration
	Usage load.Usage
	Limit time.Duration

	// The facts its verdict is judged from (sched.Judge), also written to its metrics line (design §4.8.9). Mode is
	// the scheduler mode it ran under: "off", "observe" or "enforce". Exit is the job's last step's own exit code
	// when that step exited by itself; nil when something else ended the job (a stop, a memory kill, idem or Docker).
	// Net: the job can reach the network. Hung: the hang rule stopped it (design §4.8.6). StoppedBy is what stopped
	// it, in every mode: StopTimeout, StopRunDeadline or StopInterrupt.
	Mode      string
	Exit      *int
	Net, Hung bool
	StoppedBy string
}

// What stopped a job before it could give a verdict (JobResult.Stop, and the metrics line's stop).
const (
	StopTimeout     = "timeout"
	StopRunDeadline = "run-deadline"
	// StopInterrupt: a signal ended the run while the job worked. JobResult.Stop stays empty; the run is interrupted
	// (ErrInterrupted), not too slow.
	StopInterrupt = "interrupt"
)

// Facts is what the job's verdict is judged from, with the scheduler in mode. Started is the not-started mark turned
// around, as on the metrics line; IdemError is a job idem or Docker could not run or follow, which was not stopped
// before it started.
func (j JobResult) Facts(mode string) sched.JobFacts {
	f := sched.JobFacts{Mode: mode, Started: !j.NotStarted, StartFailed: j.StartFailed, Stop: j.StoppedBy, Hung: j.Hung,
		Net: j.Net, OOM: j.Resource, IdemError: j.NotTested && !j.NotStarted, Cancelled: j.Cancelled}
	if j.Exit != nil {
		code := *j.Exit
		f.Exit = &code
	}
	return f
}

// Verdict is Judge of the job's facts, in the mode it ran under.
func (j JobResult) Verdict() sched.Verdict {
	return sched.Judge(j.Facts(j.Mode))
}

// Failure reports whether the job failed by itself (sched.Judge), or was killed for memory, which is a failure of the
// run as before 0.4 (design §4.8.6). A skipped or cancelled job never is.
func (j JobResult) Failure() bool {
	if j.Skipped || j.Cancelled {
		return false
	}
	v := j.Verdict()
	return v == sched.VerdictFailure || v == sched.VerdictResource
}

// couldNotRun reports whether the job is not tested because Docker could not start its container or idem or Docker
// failed, not the command (design §7.1). A job a clock, a signal or a queue limit stopped is not one.
func (j JobResult) couldNotRun() bool {
	f := j.Facts(j.Mode)
	return !j.Skipped && f.Stop == "" && !f.Cancelled && (f.StartFailed || f.IdemError) && sched.Judge(f) == sched.VerdictNotTested
}

// IdemFailed reports whether idem or Docker failed the job, not its command, so it is not tested (sched.Judge). It
// leaves out a job whose container Docker could not start, and one a stop or a queue limit ended. A post-deploy step
// says such a job "could not run".
func (j JobResult) IdemFailed() bool {
	return j.couldNotRun() && !j.StartFailed
}

// Result is a run's outcome.
type Result struct {
	OK       bool
	Partial  bool
	Reuse    bool
	Native   bool
	Jobs     []JobResult // non-live jobs, in run order
	Live     []JobResult
	Duration time.Duration
	Platform string
	Digest   string
	Index    string
	// Deadline is limits.run when it ended the run, else 0. A post-deploy target has no run clock, so never.
	Deadline time.Duration
}

// Failed lists the failed jobs in config order: those sched.Judge finds failed by their own step, or killed for
// memory. Never a job skipped, not started, cancelled, stopped by a clock or a signal, or one idem or Docker failed
// whose step did not fail (IdemFailed). With the scheduler off, a job working when the run deadline fell, or stopped
// by its timeout, is failed.
func (r *Result) Failed(order []string) []string {
	return r.pick(order, JobResult.Failure)
}

// Slow lists the jobs a clock stopped (their timeout or limits.run), in config order.
func (r *Result) Slow(order []string) []string {
	return r.pick(order, func(j JobResult) bool { return j.Stop != "" })
}

// NotStarted lists the jobs that never started because the run ended first, in config order.
func (r *Result) NotStarted(order []string) []string {
	return r.pick(order, func(j JobResult) bool { return j.NotStarted })
}

// Cancelled lists the jobs a queue limit after a failure stopped while they worked, in config order.
func (r *Result) Cancelled(order []string) []string {
	return r.pick(order, func(j JobResult) bool { return j.Cancelled })
}

// IdemFailed lists the jobs that are not tested because idem or Docker failed them after they started (no log file,
// outputs it could not hash) and whose own step did not fail, in config order. Beside a failure they are named here,
// not as failed; alone they make the run's NotTestedError.
func (r *Result) IdemFailed(order []string) []string {
	return r.pick(order, JobResult.IdemFailed)
}

// NotTestedError is a run in which Docker could not start a container of some job, or idem or Docker failed a job
// (no log file, outputs it could not hash), and no job failed by itself: it tested nothing it could vouch for, so it
// is not tested, not failed. Nothing is recorded or posted, and it exits 2 (design §7.1).
type NotTestedError struct {
	Jobs   []string
	Reason string // the first job's
}

func (e *NotTestedError) Error() string {
	return fmt.Sprintf("not tested: %s: %s", strings.Join(e.Jobs, ", "), e.Reason)
}

// IsNotTested reports whether err is a *NotTestedError.
func IsNotTested(err error) bool {
	var nt *NotTestedError
	return errors.As(err, &nt)
}

// SlowError is a run in which a clock stopped a job (its timeout, or limits.run), limits.run kept a job from
// starting, or a job with the network on made no progress for its hang window, and no job failed by itself, in observe
// or enforce. How fast the job ran says how busy or slow the machine was, and a job that can reach the network may be
// waiting on it; neither says whether the code works, so the run is not tested: nothing is recorded or posted, and it
// exits 3, as a machine that stayed busy does (design §4.8.6, §7.1). The push is still blocked.
type SlowError struct {
	Jobs []JobResult // the stopped jobs, in config order
	// Waiting: the jobs limits.run kept from starting, in config order. They waited for a lock or the machine, or were
	// still to come in a later phase.
	Waiting []JobResult
	Limit   time.Duration // limits.run, when it ended the run
}

// Error says what each unfinished job was doing (design §4.8.5, §4.8.6): too slow on this machine for one its own
// timeout stopped, out of push time for one working or waiting when the run deadline fell, no progress for one the
// hang rule stopped with the network on.
func (e *SlowError) Error() string {
	var slow, late, stuck []string
	for _, j := range e.Jobs {
		switch j.Stop {
		case StopTimeout:
			p := j.Name + " "
			if j.Limit > 0 {
				p += "reached its " + j.Limit.String() + " timeout, "
			}
			slow = append(slow, p+j.ranWith())
		case StopNoProgress:
			stuck = append(stuck, j.Name+" made no progress for "+j.Limit.String()+" with the network on")
		default:
			late = append(late, j.Name+" "+j.ranWith())
		}
	}
	for _, j := range e.Waiting {
		late = append(late, j.Name+" "+j.waited())
	}
	var parts []string
	if len(slow) > 0 {
		parts = append(parts, "too slow on this machine: "+strings.Join(slow, "; "))
	}
	if len(late) > 0 || len(slow)+len(stuck) == 0 {
		p := "out of push time (limits.run"
		if e.Limit > 0 {
			p += " " + e.Limit.String()
		}
		p += ")"
		if len(late) > 0 {
			p += ": " + strings.Join(late, "; ")
		}
		parts = append(parts, p)
	}
	parts = append(parts, stuck...)
	return "not tested: " + strings.Join(parts, "; ")
}

// waited says how long a job the run's end kept from starting waited, and for what: "waited 6m10s for the e2e lock,
// held by beta e2e @ 3f1c2ab, and never started". A job of a later phase waited for nothing: "never started".
func (j JobResult) waited() string {
	switch {
	case j.Waiting != "":
		return "waited " + roundRan(j.Duration).String() + " for " + j.Waiting + ", and never started"
	case j.Duration > 0:
		return "waited " + roundRan(j.Duration).String() + " and never started"
	}
	return "never started"
}

// Names lists the stopped jobs.
func (e *SlowError) Names() []string {
	var out []string
	for _, j := range e.Jobs {
		out = append(out, j.Name)
	}
	return out
}

// HangHint is what to add to the message when a clock stopped a job: a job the hang rule did not catch may still wait
// on something (the network, or work in bursts too small to see), and its log is how to tell. Empty when no clock
// stopped a job (limits.run kept them from starting, or the hang rule stopped them).
func (e *SlowError) HangHint() string {
	if e == nil {
		return ""
	}
	for _, j := range e.Jobs {
		if j.Stop == StopTimeout || j.Stop == StopRunDeadline {
			return "; if it stops on a quiet machine too, it may be hung: see its log"
		}
	}
	return ""
}

// Stop is the run's stop for the metrics log: StopRunDeadline when limits.run stopped a job or kept one from starting,
// else StopTimeout when a job's timeout stopped one, else StopNoProgress (the hang rule, with the network on).
func (e *SlowError) Stop() string {
	if len(e.Jobs) == 0 || len(e.Waiting) > 0 {
		return StopRunDeadline
	}
	stop := StopNoProgress
	for _, j := range e.Jobs {
		switch j.Stop {
		case StopRunDeadline:
			return StopRunDeadline
		case StopTimeout:
			stop = StopTimeout
		}
	}
	return stop
}

// IsSlow reports whether err is a *SlowError.
func IsSlow(err error) bool {
	var se *SlowError
	return errors.As(err, &se)
}

// ranWith says how long a clock-stopped job ran and with how much CPU, out of the cores of the pool it ran in: "ran
// 8m0s with 5.9 of 12.0 cores". It says so when a figure is unknown.
func (j JobResult) ranWith() string {
	s := "ran " + roundRan(j.Ran).String()
	u := j.Usage
	switch {
	case u.Samples > 0 && u.Cores > 0:
		s += fmt.Sprintf(" with %.1f of %.1f cores", u.CPU, u.Cores)
	case u.Samples > 0:
		s += fmt.Sprintf(" with %.1f cores", u.CPU)
	case u.Cores > 0:
		s += fmt.Sprintf(" on %.1f cores, CPU use unknown", u.Cores)
	default:
		s += ", CPU use unknown"
	}
	return s
}

// roundRan rounds a duration for a message: to the second from a minute on, else to a tenth of a second.
func roundRan(d time.Duration) time.Duration {
	if d < time.Minute {
		return d.Round(100 * time.Millisecond)
	}
	return d.Round(time.Second)
}

// Untested is why the run tested nothing when no job failed by itself, else nil: a *NotTestedError when a job's
// container could not start or idem or Docker failed a job, else a *SlowError when a clock stopped a job or limits.run
// kept one from starting. A real failure beside either makes the run a failed run, which names only the failed jobs.
func (r *Result) Untested(order []string) error {
	if len(r.Failed(order)) > 0 {
		return nil
	}
	jobs := r.pick(order, JobResult.couldNotRun)
	if len(jobs) == 0 {
		return r.slow(order)
	}
	e := &NotTestedError{Jobs: jobs}
	for _, j := range append(append([]JobResult{}, r.Jobs...), r.Live...) {
		if j.Name == jobs[0] {
			e.Reason = j.Reason
		}
	}
	return e
}

// slow is the run's *SlowError when a clock stopped a job, or limits.run kept one from starting, else nil. The caller
// has checked that no job failed.
func (r *Result) slow(order []string) error {
	names := r.Slow(order)
	var waiting []string
	if r.Deadline > 0 {
		waiting = r.NotStarted(order)
	}
	if len(names)+len(waiting) == 0 {
		return nil
	}
	by := map[string]JobResult{}
	for _, j := range append(append([]JobResult{}, r.Jobs...), r.Live...) {
		by[j.Name] = j
	}
	e := &SlowError{Limit: r.Deadline}
	for _, n := range names {
		e.Jobs = append(e.Jobs, by[n])
	}
	for _, n := range waiting {
		e.Waiting = append(e.Waiting, by[n])
	}
	return e
}

// ErrInterrupted is what errors.Is matches when a signal (Ctrl-C, SIGTERM, SIGHUP) ended the run: it tested nothing,
// so nothing is recorded or posted (design §7.1).
var ErrInterrupted = errors.New("interrupted")

func (r *Result) pick(order []string, keep func(JobResult) bool) []string {
	in := map[string]bool{}
	for _, j := range append(append([]JobResult{}, r.Jobs...), r.Live...) {
		if keep(j) {
			in[j.Name] = true
		}
	}
	var out []string
	for _, n := range order {
		if in[n] {
			out = append(out, n)
		}
	}
	return out
}

// ErrQueueAfterFailure is what errors.Is matches when the queue limit ended a wait after a job of the run had
// already failed (design §4.8.5). The run is an ordinary failed run, not machine-busy.
var ErrQueueAfterFailure = errors.New("queue limit reached after a job failed")

// Run executes the plan. It returns an error only when the run could not start or was cut short; job failures
// are in the Result.
func Run(ctx context.Context, o Options) (*Result, error) {
	started := time.Now()
	// The plan is checked before anything is pulled or created: an unknown job touches nothing.
	p, err := plan.Build(o.Config, o.Mode, o.Only)
	if err != nil {
		return nil, &PreconditionError{err}
	}
	s, err := Open(ctx, o)
	if err != nil {
		if IsPrecondition(err) {
			return &Result{Partial: p.Partial, Reuse: o.Mode == plan.Reuse, Native: o.Native}, err
		}
		return nil, err
	}
	defer s.Close()
	res, err := s.RunJobs(ctx, o.Only)
	if res != nil {
		res.Duration = time.Since(started)
	}
	return res, err
}

func runJob(ctx context.Context, o Options, ex executor, job *config.Job) JobResult {
	// A native step runs on the host, and so can reach the network.
	r := JobResult{Name: job.Name, Live: job.Live, LogPath: filepath.Join(o.LogDir, job.Name+".log"), Mode: o.schedMode(),
		Net: job.Network || o.Native}
	logf, err := os.Create(r.LogPath)
	if err != nil {
		r.Reason, r.NotTested = err.Error(), true
		o.View.Done(viewJob(r, nil))
		return r
	}
	defer logf.Close()
	waitStart := time.Now() // a job the run's end keeps from starting waited from here
	if job.Exclusive != "" {
		me := lock.Holder{PID: os.Getpid(), RunID: o.RunID, Repo: filepath.Base(o.Repo.Dir), Sha: o.Sha, Job: job.Name, Version: version.Version}
		lstart := time.Now()
		var lwhy string
		// No run clock (a target's session): its own clock leaves the wait out, so limits.queue bounds it in observe
		// too (design §4.9).
		unclocked := o.RunLimit < 0
		lctx, lcancel := o.Monitor.BoundLockWait(ctx, unclocked)
		resume := o.pause()
		release, err := lock.Acquire(lctx, o.LockDir, job.Exclusive, me, o.Alive, func(s string) { lwhy = s; o.View.Waiting(job.Name, s) })
		resume()
		// Also on success: a lock taken just after the queue limit ran out is still a refusal.
		if err = o.Monitor.LockWaitErr(ctx, lctx, err, lstart, lwhy, unclocked); err != nil && release != nil {
			release()
		}
		lcancel()
		if err != nil {
			var busy *load.BusyError
			switch {
			case errors.As(err, &busy):
				o.refuse(&r, busy)
			case ctx.Err() != nil && o.Monitor.Enabled():
				// The run ended while the job waited for the lock: the message names who held it then.
				r.Reason, r.NotStarted = "run stopped: "+context.Cause(ctx).Error(), true
				r.Duration, r.Waiting = time.Since(waitStart), "the "+job.Exclusive+" lock"
				if h := lock.Held(o.LockDir, job.Exclusive); h != nil {
					r.Waiting += ", held by " + h.Name()
				}
			default:
				r.Reason = "while waiting for the " + job.Exclusive + " lock: " + err.Error()
			}
			r.NotTested = true
			fmt.Fprintf(logf, "[idem] %s\n", r.Reason)
			o.View.Done(viewJob(r, nil))
			return r
		}
		defer release()
	}
	timeout := job.Timeout
	if timeout == 0 {
		timeout = o.Config.Limits.Job
	}
	start := time.Now()
	started := false
	// memRetried: the memory kill has had its retry. slowRetried: the install's timeout has had its retry.
	memRetried, slowRetried := false, false
	for attempt := 0; ; attempt++ {
		// Observe and off never wait here. Enforce waits for room, and gives up with a *load.BusyError after
		// limits.queue: the run is refused, not failed.
		resume := o.pause()
		var waiting string // what the job last waited for, should the run end first
		slot, err := o.Monitor.Enter(ctx, job, o.Native, func(why string) {
			waiting = load.WaitingFor(waiting, why)
			o.View.Waiting(job.Name, why)
		})
		resume()
		if err != nil {
			var busy *load.BusyError
			switch {
			case attempt > 0:
				// A memory-kill retry the run's end kept from starting: the job ran once and was killed, and its
				// reason says so. It is not a job that never started.
				if errors.As(err, &busy) {
					o.refuse(&r, busy)
					r.NotStarted = false
				} else {
					// The run ended while the retry waited for the machine. In enforce one memory kill is never the
					// verdict (design §4.8.6): the job is not tested, and its reason keeps the kill.
					r.Resource, r.StoppedBy = false, runStop(ctx)
					if r.StoppedBy == StopRunDeadline {
						r.Stop = StopRunDeadline
					}
					// A queue limit reached after another job's failure cancels it (design §4.8.5), as it would a
					// working job: it is listed, never failed.
					r.Cancelled, _ = o.stoppedBy(ctx)
					r.Reason += "; the retry never started: run stopped: " + context.Cause(ctx).Error()
				}
			case errors.As(err, &busy):
				o.refuse(&r, busy)
				r.NotTested = true
			default:
				// Enter fails only when the run ended while the job waited for the machine.
				r.Reason, r.NotStarted, r.NotTested = "run stopped: "+context.Cause(ctx).Error(), true, true
				r.Waiting = waiting
			}
			r.Duration = time.Since(start)
			if r.NotStarted {
				r.Duration = time.Since(waitStart)
			}
			fmt.Fprintf(logf, "[idem] %s\n", r.Reason)
			o.View.Done(viewJob(r, nil))
			return r
		}
		// A run that ended meanwhile (its deadline fell as the job was admitted) never starts the job: it is not
		// started, not cancelled after it started.
		if attempt == 0 && o.Monitor.Enabled() && o.hasEnded(ctx) {
			slot.Done(load.JobEnd{NotStarted: true, Net: r.Net})
			r.Reason, r.NotStarted, r.NotTested = "run stopped: "+o.endCause(ctx).Error(), true, true
			r.Duration, r.Waiting = time.Since(waitStart), waiting
			fmt.Fprintf(logf, "[idem] %s\n", r.Reason)
			o.View.Done(viewJob(r, nil))
			return r
		}
		if !started {
			o.View.Started(job.Name)
			started = true
		}
		killed := r.Reason // on the retry: why the first attempt was killed
		r.OK, r.Reason, r.Resource, r.Outputs, r.NotTested, r.Cancelled = false, "", false, nil, false, false
		stopped, timedOut := false, false
		r.Stop, r.StoppedBy, r.Exit, r.Hung = "", "", nil, false
		_, _, limitMem := o.Monitor.Limits(job.Name)
		ran := time.Now()
		jctx, cancel := context.WithTimeout(ctx, timeout)
		hang := o.startHang(jctx, ex, job)
		for i, step := range job.Steps {
			fmt.Fprintf(logf, "$ %s\n", stepText(step))
			// Each step runs under its own sctx, which the hang rule ends with errHung (design §4.8.6).
			sctx, stopStep := context.WithCancelCause(jctx)
			hang.stepStarted(attempt*1000+i, step, stopStep)
			o.running.start(job.Name)
			code, err := ex.step(sctx, job, attempt*1000+i, step, hang.log(logf))
			o.running.end(job.Name)
			hang.stepEnded(logf)
			// Hung only when idem's stop ended the step: a step whose own exit reached Run first ran to its end, and its
			// exit is the verdict (Run returns an error only when its context ended first).
			hung := err != nil && errors.Is(context.Cause(sctx), errHung)
			stopStep(nil)
			// Exit is the step's own code only when the step exited by itself. After a stop idem sent it says nothing:
			// a runner that traps SIGTERM exits 0.
			r.Exit = nil
			var oom *oomError
			switch {
			case hung:
				// No output, CPU or disk use for the window: a failure with the network off, not tested with it on.
				r.Hung, r.Reason = true, hungReason(hang.window(), r.Net)
				if r.Net {
					r.StoppedBy = StopNoProgress
				}
			case jctx.Err() != nil && ctx.Err() == nil:
				r.Reason, timedOut = fmt.Sprintf("timed out after %s", timeout), true
				r.StoppedBy = StopTimeout
			case ctx.Err() != nil:
				r.Reason = "run stopped: " + context.Cause(ctx).Error()
				r.Cancelled, stopped = o.stoppedBy(ctx)
				r.StoppedBy = runStop(ctx)
				timedOut = r.StoppedBy == StopRunDeadline
			case errors.As(err, &oom):
				r.Reason, r.Resource = oom.Error(), true
			case docker.IsStartError(err):
				// Docker could not start the step's container: the command never ran (design §7.1).
				r.Reason, r.NotTested, r.NotStarted, r.StartFailed = err.Error(), true, true, true
				if attempt > 0 {
					// The retry after a memory kill: in enforce one kill is never the verdict (design §4.8.6), so the job
					// is not tested, and its reason keeps the kill.
					r.Reason = killed + "; the retry did not start: " + r.Reason
				}
			case err != nil: // idem or Docker failed, not the command
				r.Reason, r.NotTested = err.Error(), true
			default:
				r.Exit = &code
				if code != 0 {
					r.Reason = fmt.Sprintf("exit code %d", code)
				}
			}
			if r.Reason != "" {
				break
			}
		}
		cancel()
		hang.wait()
		r.Ran = time.Since(ran)
		// An install its own timeout stopped is tried once more with a larger budget (design §4.8.5). Not a stop the
		// run ended (the push clock, a signal, a queue limit), and not a hang or a failure: only its own clock.
		var slowRetry time.Duration
		if !slowRetried && isInstall(job) && r.StoppedBy == StopTimeout && !r.Hung && ctx.Err() == nil {
			slowRetry, _ = installRetryTimeout(timeout)
		}
		if r.Reason == "" {
			r.OK = true
		} else if ctx.Err() == nil && slowRetry == 0 {
			o.countFailing(r)
		}
		r.Duration = time.Since(start)
		if r.Reason != "" {
			fmt.Fprintf(logf, "\n[idem] %s\n", r.Reason)
		}
		if outs, err := ex.finish(ctx, job, r.OK); err != nil {
			fmt.Fprintf(logf, "[idem] after the job: %v\n", err)
			if r.OK {
				// The steps exited 0, so their exit stands: idem failing after them is not tested (sched.Judge).
				r.OK, r.Reason, r.NotTested = false, err.Error(), true
				if ctx.Err() != nil {
					// The run ended while idem finished with the job: the end stops it, as it stops a working step.
					if r.Cancelled, stopped = o.stoppedBy(ctx); r.Cancelled {
						r.Reason, r.NotTested = "run stopped: "+context.Cause(ctx).Error(), false
					} else {
						// The deadline that fell while idem finished with a job whose steps passed stopped it too.
						r.StoppedBy = runStop(ctx)
						timedOut = r.StoppedBy == StopRunDeadline
					}
				} else {
					o.countFailing(r)
				}
			}
		} else {
			r.Outputs = outs
		}
		// A clock stop that leaves the job not tested (observe, enforce) is labeled: too slow for its own timeout, out of
		// push time for limits.run (SlowError). With the scheduler off it is a failure, as before §4.8, and has no label.
		// So is a hang with the network on: no progress (design §4.8.6).
		switch r.StoppedBy {
		case StopTimeout, StopRunDeadline, StopNoProgress:
			if r.Verdict() == sched.VerdictNotTested {
				r.Stop = r.StoppedBy
			}
		}
		// A container that never started is not a run of the job: its metrics line is marked, like a job the run's end
		// kept from starting, and the learned weight leaves it out. A job a signal stopped is not tested either (design
		// §7.1): its line says so, so the report keeps its partial work out; the run is interrupted, not too slow.
		f := r.Facts(r.Mode)
		slot.Done(load.JobEnd{OK: r.OK, Exit: f.Exit, Resource: r.Resource, Cancelled: stopped, TimedOut: timedOut,
			NotStarted: r.StartFailed, Stop: r.StoppedBy, Net: r.Net, Hung: r.Hung, IdemErr: f.IdemError,
			CouldNotStart: r.StartFailed, Attempt: attempt})
		if slowRetry > 0 && ctx.Err() == nil {
			// The first attempt's metrics line says it timed out. Its containers go before the retry starts new ones.
			msg := fmt.Sprintf("%s timed out after %s, retrying once with %s", job.Name, timeout, slowRetry)
			fmt.Fprintf(logf, "[idem] %s\n", msg)
			o.View.Note(msg)
			if d, ok := ex.(discarder); ok {
				d.discard(ctx, job.Name)
			}
			timeout, slowRetried = slowRetry, true
			r.Stop, r.StoppedBy = "", ""
			continue
		}
		if r.Stop != "" {
			r.Usage, r.Limit = o.Monitor.Usage(job.Name), timeout
			if r.Stop == StopNoProgress {
				r.Limit = hang.window() // the reason says it all: its CPU is near none by definition
			} else {
				var rd runDeadline
				if r.Stop == StopRunDeadline && errors.As(context.Cause(ctx), &rd) {
					r.Reason, r.Limit = fmt.Sprintf("stopped at limits.run (%s)", rd.limit), rd.limit
				}
				r.Reason = fmt.Sprintf("%s, not tested: %s", r.Reason, r.ranWith())
			}
		}
		if !r.Resource || !o.Monitor.Enforcing() {
			break
		}
		if !memRetried {
			memRetried = true
			// Killed for memory: once more, admitted for 1.5 times the memory (design §4.8.6).
			o.Monitor.Boost(job.Name, 1.5)
			fmt.Fprintf(logf, "[idem] retrying once with 1.5 times the memory weight\n")
			continue
		}
		p := o.Monitor.Peak(job.Name)
		r.Fatal = &load.ResourceError{Job: job.Name, PeakMem: p.Mem, PeakCPU: p.CPU, LimitMem: limitMem, Attempts: attempt + 1, Exhausted: "memory"}
		if o.abort != nil {
			o.abort(r.Fatal)
		}
		break
	}
	logf.Sync()
	o.View.Done(viewJob(r, tail(r.LogPath, 40)))
	return r
}

func stepText(s config.Step) string {
	if s.Uses != "" {
		return "uses " + s.Uses
	}
	return s.Run
}

func viewJob(r JobResult, logTail []string) ui.Job {
	j := ui.Job{Name: r.Name, OK: r.OK, Skipped: r.Skipped, Stopped: r.NotStarted || r.Cancelled || r.Stop != "",
		TooSlow: r.Stop != "", Live: r.Live, Duration: r.Duration, Reason: r.Reason}
	// A job a clock stopped keeps its log: it is not tested, but it may be hung, and the log is how to tell.
	if !r.OK && !r.Skipped && (!j.Stopped || j.TooSlow) {
		j.LogTail, j.LogPath = logTail, r.LogPath
	}
	var keys []string
	for k := range r.Outputs {
		keys = append(keys, k)
	}
	for _, k := range sortStrings(keys) {
		h := r.Outputs[k]
		if len(h) > 14 {
			h = h[:14] + "…"
		}
		j.Detail = strings.TrimSpace(j.Detail + " " + k + " " + h)
	}
	return j
}

func tail(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return lines
}

// executor runs one step of a job and finishes a job (artifacts, outputs).
type executor interface {
	step(ctx context.Context, job *config.Job, i int, s config.Step, log io.Writer) (int, error)
	finish(ctx context.Context, job *config.Job, ok bool) (map[string]string, error)
}

// refuse ends the run for a job that waited limits.queue (design §4.8.5). With no failed job yet it is machine-busy:
// the run is refused (exit 3) and the job carries the *load.BusyError as Fatal. When a job of the session already
// finished and failed, the run is an ordinary failed run instead: the cause is ErrQueueAfterFailure, which is not a
// refusal. Either way this job never started.
func (o Options) refuse(r *JobResult, busy *load.BusyError) {
	var cause error = busy
	if n := o.failedJobs(); n > 0 {
		cause = &queueAfterFailure{failed: n, job: r.Name, busy: busy}
	} else {
		r.Fatal = busy
	}
	r.Reason, r.NotStarted = cause.Error(), true
	if o.abort != nil {
		o.abort(cause)
	}
}

func (o Options) failedJobs() int {
	if o.failures == nil {
		return 0
	}
	return o.failures()
}

// schedMode is the scheduler mode the run's jobs are judged in: "off" with no monitor.
func (o Options) schedMode() string {
	if !o.Monitor.Enabled() {
		return string(userconfig.Off)
	}
	return string(o.Monitor.Mode)
}

// maxInstallTimeout caps the budget of an install job's retry (design §4.8.5).
const maxInstallTimeout = 20 * time.Minute

// installRetryTimeout is the budget of the one retry of an install job its own timeout stopped: twice the timeout, at
// most maxInstallTimeout. ok is false when that is no more than the timeout, so a retry would change nothing.
func installRetryTimeout(timeout time.Duration) (retry time.Duration, ok bool) {
	retry = min(2*timeout, maxInstallTimeout)
	if retry <= timeout {
		return 0, false
	}
	return retry, true
}

// isInstall is the job that fetches the repo's packages: named install, with the network on. A slow network, not the
// code, usually decides how long it takes.
func isInstall(job *config.Job) bool {
	return job.Name == "install" && job.Network
}

// countFailing tells the session that r failed, when Judge says so, as soon as idem knows: before it has finished
// with the job (design §4.8.5). A memory kill counts too, except in enforce, where it is retried or refused.
func (o Options) countFailing(r JobResult) {
	if o.failing == nil || !r.Failure() || (r.Verdict() == sched.VerdictResource && o.Monitor.Enforcing()) {
		return
	}
	o.failing(r.Name)
}

// runStop is what the run's end, which has come, stopped a working job with: StopRunDeadline for limits.run,
// StopInterrupt for a signal, and "" for a refusal or a queue limit (the job's cancelled mark says so).
func runStop(ctx context.Context) string {
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, ErrRunDeadline):
		return StopRunDeadline
	case interrupted(cause):
		return StopInterrupt
	}
	return ""
}

// stoppedBy says how the run's end, which has come, stops a job that was working. cancelled: another job's queue
// limit ended the run after a job had failed, so this job is cancelled, not failed (design §4.8.5). stopped: the
// job's metrics line carries the cancelled mark, for that or a refusal: a cut-short run is not a sample. A job a
// refusal stops has no exit and no stop, so sched.Judge makes it not tested (the run exits 3 and nothing is posted).
// The run deadline is neither: it is the job's stop (runStop), a failure only with the scheduler off.
func (o Options) stoppedBy(ctx context.Context) (cancelled, stopped bool) {
	cause := context.Cause(ctx)
	cancelled = o.Monitor.Enabled() && errors.Is(cause, ErrQueueAfterFailure)
	return cancelled, cancelled || (o.Monitor.Enabled() && load.IsRefusal(cause))
}

// interrupted reports whether cause, why the run ended, is a signal: not the run clock, a refusal or a queue limit
// reached after a failure.
func interrupted(cause error) bool {
	return cause != nil && !errors.Is(cause, ErrRunDeadline) && !errors.Is(cause, ErrQueueAfterFailure) && !load.IsRefusal(cause)
}

// hasEnded reports whether the run ended: ctx is done, or the session's run is (its clock ends the run before ctx
// hears of it).
func (o Options) hasEnded(ctx context.Context) bool {
	return ctx.Err() != nil || (o.ended != nil && o.ended())
}

// endCause is why the run ended, for a job that never started.
func (o Options) endCause(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if o.cause != nil {
		if err := o.cause(); err != nil {
			return err
		}
	}
	return context.Canceled
}

// queueAfterFailure is the cause of a run whose queue limit ran out after a job had failed. It does not unwrap to
// the *load.BusyError, so load.IsRefusal is false and the run exits 1, not 3.
type queueAfterFailure struct {
	failed int
	job    string
	busy   *load.BusyError
}

func (e *queueAfterFailure) Error() string {
	return fmt.Sprintf("%d job(s) failed; %s never started: %s", e.failed, e.job, e.busy.Facts())
}

func (e *queueAfterFailure) Is(target error) bool { return target == ErrQueueAfterFailure }

// pause starts a wait that a target's clock leaves out; the func it returns ends it.
func (o Options) pause() func() {
	if o.Pause == nil {
		return func() {}
	}
	if resume := o.Pause(); resume != nil {
		return resume
	}
	return func() {}
}

// jobEnv is the environment of a step: config env, then the target's env (nil outside a target), then job env,
// then step env, then idem's own.
func jobEnv(c *config.Config, target map[string]string, job *config.Job, s config.Step, tree string) map[string]string {
	env := map[string]string{}
	for _, m := range []map[string]string{c.Env, target, job.Env, s.Env} {
		for k, v := range m {
			env[k] = v
		}
	}
	env["IDEM"] = "1"
	env["IDEM_TREE"] = tree
	return env
}

// oomError is a container the kernel killed for memory.
type oomError struct{ limit int64 }

func (e *oomError) Error() string {
	if e.limit > 0 {
		return fmt.Sprintf("killed: out of memory (limit %.1f GiB)", float64(e.limit)/(1<<30))
	}
	return "killed: out of memory"
}

// idemCPUs is the IDEM_CPUS a container job's steps get: advice on how many workers to start, set at admission from
// the cap less the other load (design §4.8.4), never a limit. Empty unless the scheduler enforces (observe changes
// nothing a job can see), and always empty for a native job (design §4.8.7).
func idemCPUs(m *load.Monitor, job string, native bool) string {
	if native {
		return ""
	}
	if n := m.IdemCPUs(job); n > 0 {
		return strconv.Itoa(n)
	}
	return ""
}

// ---- native mode -------------------------------------------------------------------------------------------

type nativeExec struct{ o Options }

// nativeHostVars are the host variables a native step keeps: enough to find tools, nothing credential-shaped.
var nativeHostVars = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TERM", "LANG", "LC_ALL"}

func (n *nativeExec) step(ctx context.Context, job *config.Job, _ int, s config.Step, log io.Writer) (int, error) {
	if s.Uses != "" {
		b := n.o.Builtins[s.Uses]
		if b == nil {
			return -1, fmt.Errorf("built-in %s is not available", s.Uses)
		}
		return b(ctx, s, log)
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", s.Run)
	cmd.Dir = n.o.Repo.Dir
	cmd.Stdout, cmd.Stderr = log, log
	// The step runs in its own process group: a timeout or cancel stops everything it started (browsers, dev
	// servers), and the job's lock is held until the group is gone.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	for _, k := range nativeHostVars {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	for k, v := range jobEnv(n.o.Config, n.o.Env, job, s, n.o.Tree) {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// No IDEM_CPUS: a native step has no CPU quota (design §4.8.7).
	err := cmd.Run()
	if cmd.Process != nil {
		reapGroup(cmd.Process.Pid)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// reapGroup stops whatever is left of a step's process group: SIGTERM, then SIGKILL after 10 s, and waits
// (bounded) until no member remains.
func reapGroup(pgid int) {
	if syscall.Kill(-pgid, 0) != nil {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	deadline := time.Now().Add(10 * time.Second)
	for syscall.Kill(-pgid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			deadline = time.Now().Add(5 * time.Second)
		}
		time.Sleep(50 * time.Millisecond)
		if time.Now().After(deadline.Add(5 * time.Second)) {
			return
		}
	}
}

func (n *nativeExec) finish(_ context.Context, job *config.Job, ok bool) (map[string]string, error) {
	if !ok || len(job.Outputs) == 0 {
		return nil, nil
	}
	return hashOutputsNative(n.o.Repo.Dir, job.Outputs)
}

// ---- container mode ----------------------------------------------------------------------------------------

type containerExec struct {
	o          Options
	image      string
	volume     string
	holder     string
	labels     map[string]string
	mu         sync.Mutex
	containers []string
	lastRan    map[string]string   // job → name of the last container that ran for it
	byJob      map[string][]string // job → every container that ran for it, for discard
	ctx        context.Context
	reads      atomic.Int64 // ReadFile containers so far, for unique names
}

func newContainerExec(ctx context.Context, o Options, res *Result) (*containerExec, error) {
	c := o.Config
	if !c.Image.Pinned() {
		return nil, fmt.Errorf("%w: run `idem image bump`", ErrNotPinned)
	}
	if len(c.Image.Inputs.Files)+len(c.Image.Inputs.PackageJSON)+len(c.Image.Inputs.LockfilePackages) > 0 {
		h, err := imageinputs.Hash(o.Repo.TreeFS(o.Sha), c.Image.Inputs)
		if err != nil {
			return nil, err
		}
		if h != c.Image.InputsHash {
			return nil, fmt.Errorf("%w: the tree's image inputs hash is %s, the pin was made for %s", ErrInputsChanged, h, c.Image.InputsHash)
		}
	}
	platform := o.Platform
	if platform == "" {
		p, err := o.Docker.ServerPlatform(ctx)
		if err != nil {
			return nil, err
		}
		platform = p
	}
	digest, ok := c.Image.Platforms[platform]
	if !ok {
		return nil, fmt.Errorf("this machine runs %s; .idem.yml pins only %s", platform, platformList(c.Image.Platforms))
	}
	image := c.Image.Ref + "@" + digest
	if !o.Docker.HasImage(ctx, image) {
		return nil, fmt.Errorf("%w: %s (run `idem image pull`)", ErrImageMissing, image)
	}
	if c.Image.InputsHash != "" {
		label, err := o.Docker.ImageLabel(ctx, image, LabelInputs)
		if err != nil {
			return nil, err
		}
		if label != c.Image.InputsHash {
			return nil, fmt.Errorf("%w: image %s was built for inputs %q, not %s", ErrInputsChanged, digest[:19], label, c.Image.InputsHash)
		}
	}
	res.Platform, res.Digest, res.Index = platform, digest, c.Image.Index

	ex := &containerExec{
		o: o, image: image, ctx: ctx, lastRan: map[string]string{}, byJob: map[string][]string{},
		volume: "idem-" + o.RunID,
		holder: "idem-" + o.RunID + "-net",
		labels: map[string]string{docker.LabelRun: o.RunID, docker.LabelPID: fmt.Sprint(os.Getpid()), docker.LabelHost: o.Docker.Host},
	}
	ex.track(ex.holder) // before starting: a holder that fails to come up is still removed
	if err := o.Docker.StartNetHolder(ctx, ex.holder, ex.labels); err != nil {
		ex.cleanup()
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(o.Repo.WriteTreeTar(o.Sha, pw)) }()
	if err := o.Docker.VolumeFromTar(ctx, ex.volume, ex.labels, image, pr); err != nil {
		pr.CloseWithError(err)
		ex.cleanup()
		return nil, fmt.Errorf("exporting the tree: %w", err)
	}
	// The tree is extracted as root; a non-root image (the template's USER node) must own its workspace.
	if user, err := o.Docker.ImageUser(ctx, image); err == nil && user != "" && user != "root" && user != "0" && !strings.HasPrefix(user, "0:") {
		if err := o.Docker.ChownVolume(ctx, image, ex.volume, user, ex.labels); err != nil {
			ex.cleanup()
			return nil, fmt.Errorf("giving the workspace to %s: %w", user, err)
		}
	}
	return ex, nil
}

func platformList(m map[string]string) string {
	var ps []string
	for p := range m {
		ps = append(ps, p)
	}
	return strings.Join(sortStrings(ps), ", ")
}

func (c *containerExec) track(name string) {
	c.mu.Lock()
	c.containers = append(c.containers, name)
	c.mu.Unlock()
}

func (c *containerExec) containerName(job *config.Job, i int) string {
	return fmt.Sprintf("idem-%s-%s-%d", c.o.RunID, job.Name, i)
}

// cacheVolume names a persistent cache volume for (platform digest, path).
func (c *containerExec) cacheVolume(path string) string {
	sum := sha256.Sum256([]byte(c.image + "\x00" + path))
	return "idem-cache-" + hex.EncodeToString(sum[:8])
}

func (c *containerExec) step(ctx context.Context, job *config.Job, i int, s config.Step, log io.Writer) (int, error) {
	if s.Uses != "" {
		b := c.o.Builtins[s.Uses]
		if b == nil {
			return -1, fmt.Errorf("built-in %s is not available", s.Uses)
		}
		return b(ctx, s, log)
	}
	spec := docker.RunSpec{
		Name: c.containerName(job, i), Image: c.image, Workdir: "/work", Script: s.Run,
		Env: jobEnv(c.o.Config, c.o.Env, job, s, c.o.Tree), Network: job.Network, NetHolder: c.holder, Shm: job.Shm,
		Mounts: []docker.Mount{{Source: c.volume, Target: "/work", Volume: true}},
		Labels: c.labels,
	}
	for _, p := range job.Cache {
		if err := c.o.Docker.EnsureCacheVolume(ctx, c.cacheVolume(p), map[string]string{docker.LabelHost: c.o.Docker.Host, "idem.cache": p}); err != nil {
			return -1, err
		}
		spec.Mounts = append(spec.Mounts, docker.Mount{Source: c.cacheVolume(p), Target: p, Volume: true})
	}
	if c.o.CAFile != "" {
		spec.Mounts = append(spec.Mounts, docker.Mount{Source: c.o.CAFile, Target: "/etc/idem/ca.pem"})
		spec.Env["NODE_EXTRA_CA_CERTS"] = "/etc/idem/ca.pem"
		spec.Env["SSL_CERT_FILE"] = "/etc/idem/ca.pem"
	}
	spec.CPUs, spec.CPUShares, spec.MemoryBytes = c.o.Monitor.Limits(job.Name) // zero unless the scheduler enforces
	if n := idemCPUs(c.o.Monitor, job.Name, false); n != "" {
		spec.Env["IDEM_CPUS"] = n
	}
	c.track(spec.Name)
	c.mu.Lock()
	c.lastRan[job.Name] = spec.Name
	c.byJob[job.Name] = append(c.byJob[job.Name], spec.Name)
	c.mu.Unlock()
	code, err := c.o.Docker.Run(ctx, spec, log)
	if err == nil && code == 137 && c.o.Docker.OOMKilled(ctx, spec.Name) {
		return code, &oomError{limit: spec.MemoryBytes}
	}
	return code, err
}

func (c *containerExec) finish(ctx context.Context, job *config.Job, ok bool) (map[string]string, error) {
	c.mu.Lock()
	last := c.lastRan[job.Name]
	c.mu.Unlock()
	for _, a := range job.Artifacts {
		if last == "" {
			break // no container ran (a built-in step only): nothing in the workspace to copy from this job
		}
		// artifacts/<job>/<path as listed>: two artifacts with the same base name don't overwrite each other.
		rel := strings.TrimSuffix(a, "/")
		dest := filepath.Join(c.o.LogDir, "artifacts", job.Name, filepath.Dir(rel))
		if err := c.o.Docker.CopyOut(context.WithoutCancel(ctx), last, "/work/"+rel, dest); err != nil {
			return nil, fmt.Errorf("copying %s: %w", a, err)
		}
	}
	if !ok || len(job.Outputs) == 0 {
		return nil, nil
	}
	var out strings.Builder
	spec := docker.RunSpec{
		Name: fmt.Sprintf("idem-%s-%s-outputs", c.o.RunID, job.Name), Image: c.image, Workdir: "/work",
		Script: OutputsScript(job.Outputs), NetHolder: c.holder,
		Mounts: []docker.Mount{{Source: c.volume, Target: "/work", Volume: true}}, Labels: c.labels,
	}
	c.track(spec.Name)
	code, err := c.o.Docker.Run(ctx, spec, &out)
	if err != nil || code != 0 {
		return nil, fmt.Errorf("hashing outputs failed (exit %d): %v %s", code, err, strings.TrimSpace(out.String()))
	}
	return ParseOutputs(out.String(), job.Outputs)
}

func (c *containerExec) cleanup() {
	if c.o.Keep {
		c.o.View.Note(fmt.Sprintf("kept volume %s and containers for debugging (`docker volume rm %s` when done)", c.volume, c.volume))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c.mu.Lock()
	cs := append([]string(nil), c.containers...)
	c.mu.Unlock()
	_ = c.o.Docker.Remove(ctx, cs, []string{c.volume})
}
