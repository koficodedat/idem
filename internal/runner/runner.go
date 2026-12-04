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
	"syscall"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/imageinputs"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/ui"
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

	startClock func()      // starts the limits.run clock (at the first admission in enforce mode)
	abort      func(error) // ends the run with a cause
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
}

// Failed lists failed (not skipped) jobs in config order.
func (r *Result) Failed(order []string) []string {
	bad := map[string]bool{}
	for _, j := range append(append([]JobResult{}, r.Jobs...), r.Live...) {
		if !j.OK && !j.Skipped {
			bad[j.Name] = true
		}
	}
	var out []string
	for _, n := range order {
		if bad[n] {
			out = append(out, n)
		}
	}
	return out
}

// Run executes the plan. It returns an error only when the run could not start or was cut short; job failures
// are in the Result.
func Run(ctx context.Context, o Options) (*Result, error) {
	started := time.Now()
	p, err := plan.Build(o.Config, o.Mode, o.Only)
	if err != nil {
		return nil, &PreconditionError{err}
	}
	res := &Result{Partial: p.Partial, Reuse: o.Mode == plan.Reuse, Native: o.Native}
	if o.Parallel <= 0 {
		o.Parallel = 2
	}
	if err := os.MkdirAll(o.LogDir, 0o755); err != nil {
		return nil, err
	}
	if !o.Native && !o.Docker.HasImage(ctx, docker.NetHolderImage) {
		// Pulled before the run clock starts, like the gate image (design §4.2).
		if err := o.Docker.Pull(ctx, docker.NetHolderImage, io.Discard); err != nil {
			return res, &PreconditionError{err}
		}
	}
	// limits.run counts from the first admission when jobs wait for room (enforce), from here otherwise: time spent
	// queued for the machine is never part of it (design §4.8.3).
	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	var clockOnce sync.Once
	var clock *time.Timer
	var clockMu sync.Mutex
	o.startClock = func() {
		clockOnce.Do(func() {
			clockMu.Lock()
			clock = time.AfterFunc(o.Config.Limits.Run, func() { cancelRun(runDeadline{o.Config.Limits.Run}) })
			clockMu.Unlock()
		})
	}
	defer func() {
		clockMu.Lock()
		if clock != nil {
			clock.Stop()
		}
		clockMu.Unlock()
	}()
	o.abort = cancelRun
	if !o.Monitor.Enforcing() {
		o.startClock()
	}

	var ex executor
	if o.Native {
		ex = &nativeExec{o: o}
	} else {
		c, err := newContainerExec(runCtx, o, res)
		if err != nil {
			return res, &PreconditionError{err}
		}
		defer c.cleanup()
		ex = c
	}

	state := map[string]*JobResult{}
	var mu sync.Mutex
	for _, phase := range p.Phases {
		sem := make(chan struct{}, o.Parallel)
		var wg sync.WaitGroup
		for _, name := range phase {
			job := o.Config.Jobs[name]
			mu.Lock()
			blocked := ""
			for _, d := range job.Needs {
				if r := state[d]; r != nil && (!r.OK || r.Skipped) {
					blocked = d
					break
				}
			}
			mu.Unlock()
			if blocked != "" {
				r := &JobResult{Name: name, Live: job.Live, Skipped: true, Reason: "needs " + blocked}
				mu.Lock()
				state[name] = r
				mu.Unlock()
				o.View.Done(viewJob(*r, nil))
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				r := runJob(runCtx, o, ex, job)
				mu.Lock()
				state[name] = &r
				mu.Unlock()
			}()
		}
		wg.Wait()
	}

	for _, name := range p.Jobs() {
		r := state[name]
		if r == nil {
			continue
		}
		if r.Live {
			res.Live = append(res.Live, *r)
		} else {
			res.Jobs = append(res.Jobs, *r)
		}
	}
	res.Duration = time.Since(started)
	// A reuse with no live jobs has nothing left to run: the pass it reuses stands.
	res.OK = len(state) > 0 || (o.Mode == plan.Reuse && len(p.Jobs()) == 0)
	for _, r := range state {
		if !r.OK {
			res.OK = false
		}
	}
	if err := runCtx.Err(); err != nil {
		res.OK = false
		if ctx.Err() == nil {
			// Not the caller's cancel: limits.run, or a fatal job (machine busy, repeated memory kill).
			if cause := context.Cause(runCtx); cause != nil && !errors.Is(cause, context.Canceled) {
				return res, cause
			}
		}
		return res, err
	}
	return res, nil
}

func runJob(ctx context.Context, o Options, ex executor, job *config.Job) JobResult {
	r := JobResult{Name: job.Name, Live: job.Live, LogPath: filepath.Join(o.LogDir, job.Name+".log")}
	logf, err := os.Create(r.LogPath)
	if err != nil {
		r.Reason = err.Error()
		o.View.Done(viewJob(r, nil))
		return r
	}
	defer logf.Close()
	if job.Exclusive != "" {
		me := lock.Holder{PID: os.Getpid(), RunID: o.RunID, Repo: filepath.Base(o.Repo.Dir), Sha: o.Sha}
		lstart := time.Now()
		var lwhy string
		lctx, lcancel := o.Monitor.BoundLockWait(ctx)
		release, err := lock.Acquire(lctx, o.LockDir, job.Exclusive, me, o.Alive, func(s string) { lwhy = s; o.View.Waiting(job.Name, s) })
		// Also on success: a lock taken just after the queue limit ran out is still a refusal.
		if err = o.Monitor.LockWaitErr(ctx, lctx, err, lstart, lwhy); err != nil && release != nil {
			release()
		}
		lcancel()
		if err != nil {
			var busy *load.BusyError
			if errors.As(err, &busy) {
				r.Reason, r.Fatal = busy.Error(), busy
				if o.abort != nil {
					o.abort(busy)
				}
			} else {
				r.Reason = "while waiting for the " + job.Exclusive + " lock: " + err.Error()
			}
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
	for attempt := 0; ; attempt++ {
		// Observe and off never wait here. Enforce waits for room, and gives up with a *load.BusyError after
		// limits.queue: the run is refused, not failed.
		slot, err := o.Monitor.Enter(ctx, job, o.Native, func(why string) { o.View.Waiting(job.Name, why) })
		if err != nil {
			var busy *load.BusyError
			if errors.As(err, &busy) {
				r.Reason, r.Fatal = busy.Error(), busy
				if o.abort != nil {
					o.abort(busy)
				}
			} else {
				r.Reason = "run stopped: " + err.Error()
			}
			r.Duration = time.Since(start)
			fmt.Fprintf(logf, "[idem] %s\n", r.Reason)
			o.View.Done(viewJob(r, nil))
			return r
		}
		if o.startClock != nil {
			o.startClock()
		}
		if !started {
			o.View.Started(job.Name)
			started = true
		}
		r.OK, r.Reason, r.Resource, r.Outputs = false, "", false, nil
		limitCPU, limitMem := o.Monitor.Limits(job.Name)
		jctx, cancel := context.WithTimeout(ctx, timeout)
		for i, step := range job.Steps {
			fmt.Fprintf(logf, "$ %s\n", stepText(step))
			code, err := ex.step(jctx, job, attempt*1000+i, step, logf)
			var oom *oomError
			switch {
			case jctx.Err() != nil && ctx.Err() == nil:
				r.Reason = fmt.Sprintf("timed out after %s", timeout)
			case ctx.Err() != nil:
				r.Reason = "run stopped: " + context.Cause(ctx).Error()
			case errors.As(err, &oom):
				r.Reason, r.Resource = oom.Error(), true
			case err != nil:
				r.Reason = err.Error()
			case code != 0:
				r.Reason = fmt.Sprintf("exit code %d", code)
			}
			if r.Reason != "" {
				break
			}
		}
		cancel()
		if r.Reason == "" {
			r.OK = true
		}
		r.Duration = time.Since(start)
		if r.Reason != "" {
			fmt.Fprintf(logf, "\n[idem] %s\n", r.Reason)
		}
		if outs, err := ex.finish(ctx, job, r.OK); err != nil {
			fmt.Fprintf(logf, "[idem] after the job: %v\n", err)
			if r.OK {
				r.OK, r.Reason = false, err.Error()
			}
		} else {
			r.Outputs = outs
		}
		slot.Done(load.JobEnd{OK: r.OK, Resource: r.Resource})
		if !r.Resource || !o.Monitor.Enforcing() {
			break
		}
		if attempt == 0 {
			// Killed for memory: once more, admitted for 1.5 times the memory (design §4.8.6).
			o.Monitor.Boost(job.Name, 1.5)
			fmt.Fprintf(logf, "[idem] retrying once with 1.5 times the memory weight\n")
			continue
		}
		p := o.Monitor.Peak(job.Name)
		r.Fatal = &load.ResourceError{Job: job.Name, PeakMem: p.Mem, PeakCPU: p.CPU, LimitMem: limitMem, Attempts: attempt + 1, Exhausted: "memory"}
		_ = limitCPU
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
	j := ui.Job{Name: r.Name, OK: r.OK, Skipped: r.Skipped, Live: r.Live, Duration: r.Duration, Reason: r.Reason}
	if !r.OK && !r.Skipped {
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

// jobEnv is the environment of a step: config env, then job env, then step env, then idem's own.
func jobEnv(c *config.Config, job *config.Job, s config.Step, tree string) map[string]string {
	env := map[string]string{}
	for _, m := range []map[string]string{c.Env, job.Env, s.Env} {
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

// idemCPUs is the whole number of cores a job was admitted for, exposed to its steps as IDEM_CPUS so a test runner's
// worker count follows the weight (design §4.8.4). Empty unless the scheduler enforces: observe changes nothing a
// job can see.
func idemCPUs(m *load.Monitor, job string) string {
	if !m.Enforcing() {
		return ""
	}
	w := m.Weight(job).CPU
	if w <= 0 {
		return ""
	}
	n := int(w)
	if n < 1 {
		n = 1
	}
	return strconv.Itoa(n)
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
	for k, v := range jobEnv(n.o.Config, job, s, n.o.Tree) {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if c := idemCPUs(n.o.Monitor, job.Name); c != "" {
		cmd.Env = append(cmd.Env, "IDEM_CPUS="+c)
	}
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
	lastRan    map[string]string // job → name of the last container that ran for it
	ctx        context.Context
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
		o: o, image: image, ctx: ctx, lastRan: map[string]string{},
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
		Env: jobEnv(c.o.Config, job, s, c.o.Tree), Network: job.Network, NetHolder: c.holder, Shm: job.Shm,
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
	spec.CPUs, spec.MemoryBytes = c.o.Monitor.Limits(job.Name) // zero unless the scheduler enforces
	if n := idemCPUs(c.o.Monitor, job.Name); n != "" {
		spec.Env["IDEM_CPUS"] = n
	}
	c.track(spec.Name)
	c.mu.Lock()
	c.lastRan[job.Name] = spec.Name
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
