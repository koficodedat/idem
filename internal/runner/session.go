package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/ui"
)

// Session is one workspace that serves several batches of jobs: a run is one session with one batch, a post-deploy
// target one session with a batch per `jobs` step (design §4.9). Within a session a job runs at most once. Its calls
// run one after another: Close in particular must not overlap a running call, since it removes the workspace that
// call uses.
type Session struct {
	o         Options // with the run clock and abort wired in
	ex        executor
	cleanup   func()
	runCtx    context.Context // ends with the run clock or a fatal job
	cancelRun context.CancelCauseFunc
	clock     *runClock // limits.run; nil when the session has none
	info      Result    // the image a container session runs: Platform, Digest, Index

	mu      sync.Mutex
	state   map[string]*JobResult // every job decided in this session
	failing map[string]bool       // jobs whose steps failed, before their result is stored
	scripts map[string]bool       // names RunScript has used
	polls   map[string]string     // RunScriptPoll: the name asked for → the name used
	closed  bool                  // set by Close: no later call reaches the executor
	close   sync.Once
}

// errSessionClosed is what a call after Close returns. It never reaches the executor: a container step would start
// `docker run` on the removed volume, which Docker would recreate without labels, and nothing would remove either.
var errSessionClosed = errors.New("session closed")

// failures counts the jobs of the session that failed. A job that never started, or was cancelled, never counts:
// only a real failure turns a queue limit into a failed run (design §4.8.5).
func (s *Session) failures() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.state {
		if r.Failure() {
			n++
		}
	}
	for name := range s.failing {
		if s.state[name] == nil {
			n++
		}
	}
	return n
}

// markFailing counts job as failed from now, before runJob has finished with it and stored its result. Only a job of
// the config counts: a RunScript or RunScriptPoll attempt (a wait or match check failing until the site is ready, a
// run step) is not a job of the run, and its name never is a config job's (scriptName).
func (s *Session) markFailing(job string) {
	if s.o.Config.Jobs[job] == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing[job] = true
}

func (s *Session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Open pulls the network holder and builds the executor: in container mode, the workspace volume holding the
// commit's tree. Its errors are *PreconditionError except a log directory that can't be made. Close ends it.
func Open(ctx context.Context, o Options) (*Session, error) {
	if o.Parallel <= 0 {
		o.Parallel = 2
	}
	if err := os.MkdirAll(o.LogDir, 0o755); err != nil {
		return nil, err
	}
	if !o.Native && !o.Docker.HasImage(ctx, docker.NetHolderImage) {
		// Pulled before the run clock starts, like the gate image (design §4.2).
		if err := o.Docker.Pull(ctx, docker.NetHolderImage, io.Discard); err != nil {
			return nil, &PreconditionError{err}
		}
	}
	s := &Session{state: map[string]*JobResult{}, failing: map[string]bool{}, scripts: map[string]bool{}, polls: map[string]string{}, cleanup: func() {}}
	s.runCtx, s.cancelRun = context.WithCancelCause(ctx)
	o.abort = s.cancelRun
	o.ended = func() bool { return s.runCtx.Err() != nil }
	o.cause = func() error { return context.Cause(s.runCtx) }
	o.failures, o.failing = s.failures, s.markFailing
	o.running = &runningSteps{} // the session's jobs share its workspace: the hang rule waits while another works
	// limits.run runs from here in every mode, waits included (design §4.8.5). In observe nothing else bounds a wait
	// for an exclusive lock, so the clock must.
	s.clock = newRunClock(o, s.cancelRun)
	s.o = o
	if o.Native {
		s.ex = &nativeExec{o: o}
		return s, nil
	}
	c, err := newContainerExec(s.runCtx, o, &s.info)
	if err != nil {
		s.Close()
		return nil, &PreconditionError{err}
	}
	s.ex, s.cleanup = c, c.cleanup
	return s, nil
}

// newRunClock starts the run's limits.run clock: RunLimit when set, else the config's. A negative RunLimit means no
// clock (nil): a post-deploy target has its own.
func newRunClock(o Options, cancel context.CancelCauseFunc) *runClock {
	limit := o.RunLimit
	if limit == 0 {
		limit = o.Config.Limits.Run
	}
	return startRunClock(limit, cancel)
}

// Close removes the workspace and the containers (unless Keep) and stops the run clock. It is safe to call twice.
// RunJobs, RunScript and ReadFile called after Close return a "session closed" error without running anything.
func (s *Session) Close() {
	s.close.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.cancelRun(nil) // first: cleanup uses its own context
		s.clock.stop()
		s.cleanup()
	})
}

// call is the context of one batch: the caller's, also ended by the session's run clock, a fatal job or Close.
// sync copies an end of the session that the AfterFunc watch hasn't passed on yet.
type call struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	stop   func() bool
}

func (s *Session) begin(ctx context.Context) *call {
	bctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(s.runCtx, func() { cancel(context.Cause(s.runCtx)) })
	c := &call{ctx: bctx, cancel: cancel, stop: stop}
	s.sync(c) // a session that already ended cancels the batch at once
	return c
}

func (c *call) end() {
	c.stop()
	c.cancel(nil)
}

// ended is why the batch's run ended (the session's run first: the batch hears of it a moment later), or nil.
func (s *Session) ended(c *call) error {
	if s.runCtx.Err() != nil {
		return context.Cause(s.runCtx)
	}
	if c.ctx.Err() != nil {
		return context.Cause(c.ctx)
	}
	return nil
}

func (s *Session) sync(c *call) {
	if s.runCtx.Err() != nil {
		c.cancel(context.Cause(s.runCtx))
	}
}

// RunJobs runs names and what they need (every job of the mode when names is empty). A job already decided in
// this session is not run again: one that passed is left out of the Result, one that failed or was skipped is
// listed again so the Result names it, and its dependents are skipped. Like Run, it returns an error only when the
// batch could not start or was cut short.
func (s *Session) RunJobs(ctx context.Context, names []string) (*Result, error) {
	if s.isClosed() {
		return nil, errSessionClosed
	}
	started := time.Now()
	o := s.o
	p, err := plan.Build(o.Config, o.Mode, names)
	if err != nil {
		return nil, &PreconditionError{err}
	}
	res := &Result{Partial: p.Partial, Reuse: o.Mode == plan.Reuse, Native: o.Native,
		Platform: s.info.Platform, Digest: s.info.Digest, Index: s.info.Index}
	c := s.begin(ctx)
	defer c.end()

	ran := map[string]bool{} // decided in this batch
	for _, phase := range p.Phases {
		sem := make(chan struct{}, o.Parallel)
		var wg sync.WaitGroup
		for _, name := range phase {
			job := o.Config.Jobs[name]
			s.mu.Lock()
			if s.state[name] != nil {
				s.mu.Unlock()
				continue
			}
			blocked := ""
			for _, d := range job.Needs {
				if r := s.state[d]; r != nil && (!r.OK || r.Skipped) {
					blocked = d
					break
				}
			}
			s.mu.Unlock()
			ran[name] = true
			if cause := s.ended(c); cause != nil && o.Monitor.Enabled() {
				// The run already ended: the job never starts, and never enters the queue (design §4.8.5).
				r := &JobResult{Name: name, Live: job.Live, NotStarted: true, NotTested: true, Reason: "run stopped: " + cause.Error()}
				s.mu.Lock()
				s.state[name] = r
				s.mu.Unlock()
				o.View.Done(viewJob(*r, nil))
				continue
			}
			if blocked != "" {
				r := &JobResult{Name: name, Live: job.Live, Skipped: true, Reason: "needs " + blocked}
				s.mu.Lock()
				s.state[name] = r
				s.mu.Unlock()
				o.View.Done(viewJob(*r, nil))
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				r := runJob(c.ctx, o, s.ex, job)
				s.mu.Lock()
				s.state[name] = &r
				s.mu.Unlock()
			}()
		}
		wg.Wait()
	}

	s.mu.Lock()
	// A reuse with no live jobs has nothing left to run: the pass it reuses stands.
	res.OK = len(p.Jobs()) > 0 || o.Mode == plan.Reuse
	for _, name := range p.Jobs() {
		r := s.state[name]
		if r == nil || !r.OK {
			res.OK = false
		}
		if r == nil || (r.OK && !ran[name]) {
			continue
		}
		if r.Live {
			res.Live = append(res.Live, *r)
		} else {
			res.Jobs = append(res.Jobs, *r)
		}
	}
	s.mu.Unlock()
	res.Duration = time.Since(started)

	s.sync(c)
	var rd runDeadline
	if errors.As(context.Cause(c.ctx), &rd) {
		res.Deadline = rd.limit
	}
	// limits.run fell after every job had passed (idem was finishing the last one: artifacts, outputs): nothing was
	// cut short, and with the scheduler on the clock is no verdict (design §7.1). The run passed. A wall clock can fall
	// while no job works, so this is what keeps such a run a pass (Review Focus 3).
	allPassed := res.OK && o.Monitor.Enabled() && errors.Is(context.Cause(c.ctx), ErrRunDeadline)
	if err := c.ctx.Err(); err != nil && !allPassed {
		res.OK = false
		if ctx.Err() == nil {
			// Not the caller's cancel: the run clock, or a fatal job (machine busy, repeated memory kill).
			if cause := context.Cause(c.ctx); cause != nil && !errors.Is(cause, context.Canceled) {
				return res, cause
			}
		}
		return res, err
	}
	return res, nil
}

// RunScript runs script as the one step of a synthetic job with network access, no needs and the default job
// timeout, through the same queue, locks, logs and view as a job. A name already used by a job of the config or
// an earlier script gets a suffix ("-2"), so each has its own log and containers; the result carries it.
func (s *Session) RunScript(ctx context.Context, name, script string) JobResult {
	if s.isClosed() {
		return JobResult{Name: name, Reason: errSessionClosed.Error(), NotTested: true}
	}
	job := &config.Job{Name: s.scriptName(name), Network: true, Steps: []config.Step{{Run: script}}}
	c := s.begin(ctx)
	defer c.end()
	return runJob(c.ctx, s.o, s.ex, job)
}

// quietView hides a job's start and end: a polled script shows only the attempt that ends its step.
type quietView struct{ ui.View }

func (quietView) Started(string) {}
func (quietView) Done(ui.Job)    {}

// discarder is an executor that can remove the containers a job left, so a poll leaves none behind.
type discarder interface {
	discard(ctx context.Context, job string)
}

// RunScriptPoll is RunScript for a check that repeats until it passes (design §4.9). Every attempt of one name
// shares a log, which each attempt replaces, and its containers are removed at once. Nothing is shown: pass the
// attempt that ends the step to ShowScript.
func (s *Session) RunScriptPoll(ctx context.Context, name, script string) JobResult {
	if s.isClosed() {
		return JobResult{Name: name, Reason: errSessionClosed.Error(), NotTested: true}
	}
	s.mu.Lock()
	used, ok := s.polls[name]
	s.mu.Unlock()
	if !ok {
		used = s.scriptName(name)
		s.mu.Lock()
		s.polls[name] = used
		s.mu.Unlock()
	}
	job := &config.Job{Name: used, Network: true, Steps: []config.Step{{Run: script}}}
	c := s.begin(ctx)
	defer c.end()
	o := s.o
	o.View = quietView{o.View}
	r := runJob(c.ctx, o, s.ex, job)
	if d, ok := s.ex.(discarder); ok {
		d.discard(ctx, used)
	}
	return r
}

// ShowScript shows r, a result of RunScriptPoll, as a finished job.
func (s *Session) ShowScript(r JobResult) {
	s.o.View.Done(viewJob(r, tail(r.LogPath, 40)))
}

func (s *Session) scriptName(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := func(n string) bool { return s.scripts[n] || s.o.Config.Jobs[n] != nil }
	out := name
	for i := 2; taken(out); i++ {
		out = fmt.Sprintf("%s-%d", name, i)
	}
	s.scripts[out] = true
	return out
}

// fileReader is an executor that can read a file of its workspace.
type fileReader interface {
	readFile(ctx context.Context, rel string) ([]byte, error)
}

// maxReadFile bounds ReadFile: a file larger than this is an error, not a truncated read.
const maxReadFile = 4 << 20

// ReadFile returns a file of the session's workspace. rel must be relative and stay inside the workspace. Only a
// container session has a workspace of its own; a native session returns an error.
func (s *Session) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	clean, err := workspacePath(rel)
	if err != nil {
		return nil, err
	}
	if s.isClosed() {
		return nil, errSessionClosed
	}
	fr, ok := s.ex.(fileReader)
	if !ok {
		return nil, errors.New("reading a workspace file needs a container session, not a native one")
	}
	c := s.begin(ctx)
	defer c.end()
	return fr.readFile(c.ctx, clean)
}

// workspacePath cleans rel and refuses a path that is absolute, empty or leaves the workspace.
func workspacePath(rel string) (string, error) {
	if rel == "" || path.IsAbs(rel) {
		return "", fmt.Errorf("workspace path %q must be relative", rel)
	}
	c := path.Clean(rel)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("workspace path %q must name a file inside the workspace", rel)
	}
	return c, nil
}

// removeTimeout bounds removing a poll's or a read's containers at once. That removal outlives a cancel, so a
// `docker rm` that stalls would otherwise hold the attempt and its final status; Close removes what is left.
var removeTimeout = 30 * time.Second

// removeNow removes containers past a cancel of ctx, within removeTimeout.
func (c *containerExec) removeNow(ctx context.Context, cs []string) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancel()
	_ = c.o.Docker.Remove(rctx, cs, nil)
}

// discard removes the containers job ran, as readFile does for its own. It outlives a cancel of ctx.
func (c *containerExec) discard(ctx context.Context, job string) {
	c.mu.Lock()
	cs := c.byJob[job]
	delete(c.byJob, job)
	c.mu.Unlock()
	if len(cs) > 0 {
		c.removeNow(ctx, cs)
	}
}

// readFile runs a short container on the workspace, like the outputs hash, that prints the file.
func (c *containerExec) readFile(ctx context.Context, rel string) ([]byte, error) {
	n := c.reads.Add(1)
	out := &cappedBuffer{max: maxReadFile}
	spec := docker.RunSpec{
		// The underscore keeps the name apart from any job's containers: job names can't contain one.
		Name: fmt.Sprintf("idem-%s-read_%d", c.o.RunID, n), Image: c.image, Workdir: "/work",
		Script: `cat -- "$IDEM_PATH"`, Env: map[string]string{"IDEM_PATH": rel}, NetHolder: c.holder,
		Mounts: []docker.Mount{{Source: c.volume, Target: "/work", Volume: true}}, Labels: c.labels,
	}
	c.track(spec.Name)
	code, err := c.o.Docker.Run(ctx, spec, out)
	// Removed at once: a target may read many times, and Close removes it anyway if this fails.
	c.removeNow(ctx, []string{spec.Name})
	switch {
	case err != nil:
		return nil, fmt.Errorf("reading %s: %w", rel, err)
	case out.over:
		return nil, fmt.Errorf("reading %s: larger than %d MiB", rel, maxReadFile>>20)
	case code != 0:
		msg := out.String()
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return nil, fmt.Errorf("reading %s failed (exit %d): %s", rel, code, strings.TrimSpace(msg))
	}
	return out.Bytes(), nil
}

// cappedBuffer keeps the first max bytes and notes whether more came. It never fails a write, so the writer
// on the other end is never left blocked. The buffer is a field, not embedded: an embedded bytes.Buffer's
// ReadFrom would let io.Copy go around Write and the cap.
type cappedBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); len(p) > room {
		b.over = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *cappedBuffer) String() string { return b.buf.String() }

var _ fileReader = (*containerExec)(nil)
