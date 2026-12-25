// Package app is idem's orchestration: what `idem run`, `idem attest`, `idem status` and the git hooks do, on
// top of the pure and I/O packages. One place decides reuse, records, posting and reruns, so the commands and
// the hooks can't drift apart.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/plan"
	"github.com/koficodedat/idem/internal/postdeploy"
	"github.com/koficodedat/idem/internal/record"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/sched"
	"github.com/koficodedat/idem/internal/secrets"
	"github.com/koficodedat/idem/internal/status"
	"github.com/koficodedat/idem/internal/ui"
	"github.com/koficodedat/idem/internal/userconfig"
	"github.com/koficodedat/idem/internal/version"
)

// App is one invocation's context.
type App struct {
	Repo     *git.Repo
	Store    record.Store
	Docker   *docker.CLI
	Out      io.Writer // human output
	View     ui.View
	LockDir  string
	StateDir string
	// GitHub is created lazily (it needs a token); tests set it.
	GitHub  *github.Client
	Version string
	Now     func() time.Time
	// openSession opens a post-deploy target's workspace; nil means a container session. Tests replace it.
	openSession func(context.Context, runner.Options) (jobSession, error)
	// repoGit is what a post-deploy target reads HEAD and runs its guards with; nil means this repository. Tests
	// replace it.
	repoGit postdeploy.Git
	// hosted fetches the hosted site for a post-deploy target; nil means the real fetcher. Tests replace it.
	hosted postdeploy.Hosted
	// sample reads the machine for the scheduler; nil means the real reading. Tests replace it.
	sample func(context.Context) (sched.Sample, error)
	// repairWait and repairPoll bound and pace repairCI's wait for the verify run to finish; zero means
	// defaultRepairWait and defaultRepairPoll. sleep waits between polls; nil means a real sleep. Tests set them.
	repairWait, repairPoll time.Duration
	sleep                  func(context.Context, time.Duration)
}

// Open finds the repository at dir and sets up the shared state.
func Open(dir string, out io.Writer) (*App, error) {
	r, err := git.Open(dir)
	if err != nil {
		return nil, err
	}
	return ForRepo(r, out, nil, StateDir()), nil
}

// ForRepo builds an App for a repository that is already found. It shares nothing with another App: the output, the
// view and the Docker client are its own. A nil view is the default one over out. The hub builds one App per run.
func ForRepo(r *git.Repo, out io.Writer, view ui.View, stateDir string) *App {
	if view == nil {
		view = ui.New(out)
	}
	return &App{
		Repo: r, Store: record.Store{Dir: filepath.Join(r.CommonDir, "idem")},
		Docker:   &docker.CLI{Host: docker.HostID(stateDir)},
		Out:      out,
		View:     view,
		LockDir:  filepath.Join(stateDir, "locks"),
		StateDir: stateDir,
		Version:  version.Version,
		Now:      time.Now,
	}
}

// StateDir is $XDG_STATE_HOME/idem, else ~/.local/state/idem.
func StateDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "idem")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "idem")
}

// Config reads .idem.yml from a commit's tree (never the working directory: the run tests the commit).
func (a *App) Config(sha string) (*config.Config, error) {
	data, err := fs.ReadFile(a.Repo.TreeFS(sha), config.FileName)
	if err != nil {
		return nil, fmt.Errorf("%s at %s: %w", config.FileName, short(sha), err)
	}
	c, err := ParseConfig(data, a.Version)
	if err != nil {
		return nil, fmt.Errorf("%s at %s: %w", config.FileName, short(sha), err)
	}
	return c, nil
}

// ParseConfig parses a .idem.yml for idem version v. When the strict decode fails it reads the `idem:` minimum
// alone first: a config written for a newer idem may use keys this one does not know, so it asks for the upgrade
// instead of naming the key (design §5).
func ParseConfig(data []byte, v string) (*config.Config, error) {
	c, err := config.Parse(data)
	if err != nil {
		if verr := checkMinimum(v, config.Minimum(data)); verr != nil {
			return nil, verr
		}
		return nil, err
	}
	return c, nil
}

// LoadConfig is ParseConfig of the file at path, for the commands that read the working tree's .idem.yml.
func LoadConfig(path, v string) (*config.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := ParseConfig(data, v)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// ErrTooOld: this idem is older than the commit's `idem:` minimum.
var ErrTooOld = errors.New("idem is too old for this commit")

// ErrDockerDown: Docker did not answer when a run asked for its platform.
var ErrDockerDown = errors.New("Docker isn't answering")

// CheckVersion refuses an idem older than the config's minimum (design §5). Development builds pass.
func (a *App) CheckVersion(c *config.Config) error {
	return checkMinimum(a.Version, c.Idem)
}

// checkMinimum refuses idem version v when it is older than minimum. Development builds and no minimum pass.
func checkMinimum(v, minimum string) error {
	if minimum == "" || strings.HasSuffix(v, "-dev") {
		return nil
	}
	if semver.Compare("v"+v, "v"+minimum) < 0 {
		return fmt.Errorf("%w: it needs idem %s or newer, this is %s. Upgrade: brew upgrade koficodedat/tap/idem", ErrTooOld, minimum, v)
	}
	return nil
}

// RunOptions select what a run does.
type RunOptions struct {
	Sha      string
	Only     []string
	Native   bool
	Keep     bool
	Parallel int
	Ranges   []string // secrets scan ranges
	NoReuse  bool
	// The hub's options. Zero values are the sync run's behavior.
	//
	// RunLimit replaces limits.run when positive; negative means no run clock. AdmitAlways queues jobs for room even
	// when the user's scheduler is observe, and when it is off (the run then acts as observe: queueing is the hub's job,
	// and container limits stay with enforce). NoQueueLimit lets a job wait for room or a lock as long as it takes.
	RunLimit     time.Duration
	AdmitAlways  bool
	NoQueueLimit bool
	// HeavyGate, when set, gives out the turn on the heavy lane before a heavy job asks the scheduler's store (the
	// hub's fair order, hub plan 4.1). Nil leaves the store's FIFO.
	HeavyGate load.HeavyGate
	// Leaser, set by `idem run --native`, asks the hub for a lease for each job (hub plan 12.1). Nil leaves the jobs on the
	// scheduler's files alone, as before. A hub run sets HeavyGate instead, never both.
	Leaser load.Leaser
	// Planned, when set, is called once the run knows whether it reuses a pass, before the first job: the jobs that
	// will run are the live ones only when reuse is true.
	Planned func(reuse bool)
	// Logs, when set, is called once with the directory the job logs are written to, before the first job. The hub
	// keeps it on the run so its page can show a job's log while the job runs.
	Logs func(dir string)
}

// RunOutcome is a run plus the records written for it.
type RunOutcome struct {
	Result *runner.Result
	Run    record.Run
	Reused *record.Pass
	Tree   string
	Config *config.Config
}

// Run runs the commit's jobs (reusing a pass record when one covers the key), writes the run record and, for a
// green full container run, the pass record.
func (a *App) Run(ctx context.Context, o RunOptions) (*RunOutcome, error) {
	c, err := a.Config(o.Sha)
	if err != nil {
		return nil, err
	}
	if err := a.CheckVersion(c); err != nil {
		return nil, err
	}
	tree, err := a.Repo.Tree(o.Sha)
	if err != nil {
		return nil, err
	}
	out := &RunOutcome{Tree: tree, Config: c}
	runID := record.NewRunID(a.Now())
	mode := plan.Full
	platform := ""
	if !o.Native {
		if platform, err = a.Docker.ServerPlatform(ctx); err != nil {
			return nil, fmt.Errorf("%w (%v). Start Docker Desktop, OrbStack or Colima, or run `idem doctor`", ErrDockerDown, err)
		}
		if digest, ok := c.Image.Platforms[platform]; ok && len(o.Only) == 0 && !o.NoReuse {
			key := record.Key{Tree: tree, Digest: digest, Idem: a.Version}
			if p := a.Store.FindReuse(o.Sha, key, a.Repo.Tree); p != nil {
				out.Reused = p
				mode = plan.Reuse
			}
		}
		_, _ = a.Docker.Reap(ctx, docker.PIDAlive)
	}
	if dirty, _ := a.Repo.Dirty(); dirty > 0 && !o.Native {
		a.View.Note(fmt.Sprintf("testing commit %s; %d uncommitted file(s) are not included", short(o.Sha), dirty))
	}
	header := fmt.Sprintf("idem %s · %s @ %s", a.Version, filepath.Base(a.Repo.Dir), short(o.Sha))
	if o.Native {
		header += " · native (no status is posted)"
	} else {
		header += " · " + platform
	}
	if out.Reused != nil {
		header += fmt.Sprintf(" · reusing the pass of %s (same tree); running live checks", short(out.Reused.Sha))
	}
	a.View.Header(header)
	if o.Planned != nil {
		o.Planned(out.Reused != nil)
	}
	logDir := a.Store.LogsDir(o.Sha, runID)
	if o.Logs != nil {
		o.Logs(logDir)
	}
	mon := a.runMonitor(runID, o.Sha, c, o)
	mon.Start() // a first reading is ready by the time the first job starts
	defer mon.Stop()
	res, runErr := runner.Run(ctx, runner.Options{
		Monitor: mon, RunLimit: o.RunLimit,
		Repo: a.Repo, Config: c, Sha: o.Sha, Tree: tree, Mode: mode, Only: o.Only, Native: o.Native, Keep: o.Keep,
		Parallel: o.Parallel, Docker: a.Docker, View: a.View, RunID: runID, LockDir: a.LockDir, LogDir: logDir,
		Alive: holderAlive(a.Docker), Platform: platform, CAFile: os.Getenv("IDEM_CA"),
		Builtins: map[string]runner.Builtin{"idem/secrets": a.secretsBuiltin(o.Sha, o.Ranges, runID)},
	})
	if res == nil {
		return nil, runErr
	}
	out.Result = res
	notStarted := res.NotStarted(c.JobOrder)
	passed := 0
	for _, j := range append(append([]runner.JobResult{}, res.Jobs...), res.Live...) {
		if j.OK {
			passed++
		}
	}
	if runErr != nil && ctx.Err() != nil && !runner.IsPrecondition(runErr) {
		// A signal ended the run (Ctrl-C, SIGTERM, SIGHUP): it tested nothing. Nothing is recorded or posted, so it
		// never blocks attest for the sha and an earlier status stands (design §7.1). The metrics log hears of it.
		mon.Finish(load.RunEnd{Stop: runner.StopInterrupt, Passed: passed, Total: len(res.Jobs) + len(res.Live),
			NotStarted: len(notStarted), Duration: res.Duration})
		return out, fmt.Errorf("%w (%v): not tested", runner.ErrInterrupted, context.Cause(ctx))
	}
	if load.IsRefusal(runErr) {
		// The machine, not the code, ended this run: nothing is recorded or posted (design §4.8.5), so a later
		// pass or another machine's status stands. Only the measurement log hears of it. A queue limit reached
		// after a job had failed is not a refusal: that run is recorded and posted as the failure it is.
		var resErr *load.ResourceError
		mon.Finish(load.RunEnd{Busy: !errors.As(runErr, &resErr), Total: len(res.Jobs) + len(res.Live),
			NotStarted: len(notStarted), Duration: res.Duration})
		return out, runErr
	}
	if runErr == nil || errors.Is(runErr, runner.ErrRunDeadline) {
		// No job failed by itself, and Docker could not start a job's container or a clock (a job's timeout, limits.run)
		// stopped one: the run is not tested, not failed. Like a precondition, nothing is recorded or posted, so an
		// earlier status stands (design §7.1).
		// Untested names the jobs limits.run kept from starting, and what each waited for (design §4.8.5).
		u := res.Untested(c.JobOrder)
		if u == nil && errors.Is(runErr, runner.ErrRunDeadline) && mon.Enabled() && len(res.Failed(c.JobOrder)) == 0 {
			// limits.run ended the run and no job failed, though none is listed as stopped or not started.
			u = &runner.SlowError{Limit: res.Deadline}
		}
		if u != nil {
			runErr = u
		}
	}
	// Failed never names a job that did not start, or one a queue limit after a failure cancelled: those are listed
	// as not started or cancelled (design §4.8.5, §7.1). With the scheduler off, a job working at the run deadline is failed.
	rec := record.Run{ID: runID, Sha: o.Sha, Mode: record.ModeContainer, Partial: res.Partial, Reuse: res.Reuse,
		OK: res.OK && runErr == nil, At: a.Now().UTC(), Failed: res.Failed(c.JobOrder), NotStarted: notStarted, Cancelled: res.Cancelled(c.JobOrder),
		Slow: res.Slow(c.JobOrder)}
	if o.Native {
		rec.Mode = record.ModeNative
	}
	for _, j := range res.Jobs {
		rec.Jobs = append(rec.Jobs, withSched(jobRec(j), mon))
	}
	for _, j := range res.Live {
		rec.Live = append(rec.Live, withSched(jobRec(j), mon))
	}
	if runner.IsPrecondition(runErr) {
		return out, runErr // nothing ran: no record, nothing to post
	}
	var slow *runner.SlowError
	if runner.IsNotTested(runErr) || errors.As(runErr, &slow) {
		// Nothing tested: no record and nothing to post, but the metrics log hears of it, as of a refusal.
		stop := ""
		if slow != nil {
			stop = slow.Stop()
		}
		mon.Finish(load.RunEnd{Stop: stop, Passed: passed, Total: len(res.Jobs) + len(res.Live), NotStarted: len(notStarted), Duration: res.Duration})
		return out, runErr
	}
	if mon.Enabled() {
		rec.Outcome = mon.Finish(load.RunEnd{OK: rec.OK, DeadlineHit: errors.Is(runErr, runner.ErrRunDeadline), Passed: passed,
			Total: len(res.Jobs) + len(res.Live), NotStarted: len(notStarted), Duration: res.Duration})
		rec.HostBusy = mon.HostBusy()
	}
	if !o.Native {
		rec.Tree, rec.Platform, rec.Digest, rec.Idem = tree, res.Platform, res.Digest, a.Version
	}
	// The pass record is written before the run record that vouches for it, so an attest that sees the new run
	// also sees its pass (and checks they match).
	if rec.OK && !o.Native && !res.Partial {
		p := record.Pass{Sha: o.Sha, Tree: tree, Image: record.ImageRef{Index: res.Index, Platform: res.Platform, Digest: res.Digest},
			Idem: a.Version, StartedAt: rec.At.Add(-res.Duration), DurationMs: res.Duration.Milliseconds()}
		for _, j := range res.Jobs {
			p.Jobs = append(p.Jobs, jobRec(j))
		}
		if out.Reused != nil {
			p.Jobs, p.ReusedFrom = out.Reused.Jobs, out.Reused.Sha
		}
		if out.Reused == nil || out.Reused.Sha != o.Sha {
			if err := a.Store.WritePass(p); err != nil {
				rec.OK = false // a run whose pass couldn't be stored can't vouch for anything
				rec.Failed = append(rec.Failed, "record")
				runErr = errors.Join(runErr, err)
			}
		}
	}
	if err := a.Store.WriteRun(rec); err != nil {
		return out, errors.Join(runErr, err)
	}
	out.Run = rec
	if !rec.OK && rec.Mode == record.ModeContainer && !rec.Partial {
		a.Store.ClearPosted(o.Sha) // a later success must be posted again
	}
	_ = a.Store.Prune(a.Now(), c.Retention)
	return out, runErr
}

// runMonitor is the run's scheduler view: the user's config, the repo's own queue limit, and the hub's options.
func (a *App) runMonitor(runID, sha string, c *config.Config, o RunOptions) *load.Monitor {
	mon := a.Monitor(runID)
	mon.Sha = sha
	if c.Limits.Queue > 0 {
		mon.Queue = c.Limits.Queue // the repo's own wait beats the user config's
	}
	mon.AdmitAlways, mon.NoQueueLimit, mon.HeavyGate = o.AdmitAlways, o.NoQueueLimit, o.HeavyGate
	if o.AdmitAlways && mon.Mode == userconfig.Off {
		// Queueing is the hub's job (hub plan 4.6), so `scheduler: off` cannot turn it off for the hub's runs. They run
		// as in observe: tickets, leases and the wait for memory, and no container limits, which off never had.
		mon.Mode = userconfig.Observe
	}
	mon.Leaser = o.Leaser
	return mon
}

// withSched adds what the job's containers peaked at and what the scheduler gave it. Only run records carry it: a
// pass record is the reproducible part of a run (design §6.2).
func withSched(j record.JobRec, mon *load.Monitor) record.JobRec {
	p := mon.Peak(j.Name)
	j.PeakCPU, j.PeakMem = p.CPU, p.Mem
	if a, ok := mon.Admission(j.Name); ok {
		// QuotaCPU is the --cpus the container ran under: a heavy container's quota in enforce, else none.
		j.Lane, j.QuotaCPU, j.IdemCPUs, j.OtherCPU, j.QueueMs = string(a.Lane), a.Quota, a.IdemCPUs, a.OtherCPU, a.QueueMs
	}
	return j
}

func jobRec(j runner.JobResult) record.JobRec {
	return record.JobRec{Name: j.Name, Ms: j.Duration.Milliseconds(), OK: j.OK, Outputs: j.Outputs, NotStarted: j.NotStarted, Cancelled: j.Cancelled, Stop: j.Stop, Hung: j.Hung}
}

// Stopped names the jobs that are neither passed nor failed, for the last line: "not tested: e2e, build (idem
// failed); not started: b; cancelled: c", or "". A job a clock stopped is not tested (design §4.8.5): its timeout or
// limits.run says how fast the machine was, and the message above it says which.
func Stopped(res *runner.Result, order []string) string {
	var parts, untested []string
	untested = append(untested, res.Slow(order)...)
	for _, f := range res.IdemFailed(order) {
		untested = append(untested, f+" (idem failed)")
	}
	if len(untested) > 0 {
		parts = append(parts, "not tested: "+strings.Join(untested, ", "))
	}
	if ns := res.NotStarted(order); len(ns) > 0 {
		parts = append(parts, "not started: "+strings.Join(ns, ", "))
	}
	if c := res.Cancelled(order); len(c) > 0 {
		parts = append(parts, "cancelled: "+strings.Join(c, ", "))
	}
	return strings.Join(parts, "; ")
}

func holderAlive(d *docker.CLI) lock.Alive { return holderAliveCtx(context.Background(), d) }

// holderAliveCtx is holderAlive whose Docker question also ends with ctx. A holder that could not be asked about
// because ctx ended, or because Docker did not answer in 10 s, counts as alive: nothing is freed on a guess.
func holderAliveCtx(parent context.Context, d *docker.CLI) lock.Alive {
	return func(h lock.Holder) bool {
		if docker.PIDAlive(h.PID) {
			return true
		}
		if h.RunID == "" {
			return false
		}
		if parent.Err() != nil {
			return true
		}
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		defer cancel()
		running, err := d.RunningForRun(ctx, h.RunID)
		if err != nil {
			return parent.Err() != nil || errors.Is(ctx.Err(), context.DeadlineExceeded)
		}
		return running
	}
}

func (a *App) secretsBuiltin(sha string, ranges []string, runID string) runner.Builtin {
	return func(ctx context.Context, step config.Step, log io.Writer) (int, error) {
		return secrets.Scan{
			Docker: a.Docker, Repo: a.Repo, Sha: sha, Ranges: ranges, With: step.With, Name: "idem-" + runID,
			Labels: map[string]string{docker.LabelRun: runID, docker.LabelPID: fmt.Sprint(os.Getpid()), docker.LabelHost: a.Docker.Host},
		}.Run(ctx, log)
	}
}

// DefaultBranch is <remote>'s default branch from refs/remotes/<remote>/HEAD, else "main".
func (a *App) DefaultBranch(remote string) string {
	if ref, err := a.Repo.Run("symbolic-ref", "--quiet", "refs/remotes/"+remote+"/HEAD"); err == nil {
		return strings.TrimPrefix(ref, "refs/remotes/"+remote+"/")
	}
	return "main"
}

// Remotes lists the configured remote names.
func (a *App) Remotes() []string {
	out, _ := a.Repo.Run("remote")
	return strings.Fields(out)
}

// RemoteOf splits a remote-tracking ref name ("<remote>/<branch>") into its remote, matching configured remote
// names (which may contain "/"), longest first.
func (a *App) RemoteOf(tracking string) (string, bool) {
	best := ""
	for _, r := range a.Remotes() {
		if strings.HasPrefix(tracking, r+"/") && len(r) > len(best) {
			best = r
		}
	}
	return best, best != ""
}

// RemotesHolding lists the GitHub remotes whose remote-tracking branches contain sha, one per GitHub repo.
func (a *App) RemotesHolding(sha string) []string {
	out, err := a.Repo.Run("branch", "-r", "--contains", sha, "--format=%(refname:short)")
	if err != nil || out == "" {
		return nil
	}
	var remotes []string
	seenRepo := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		r, ok := a.RemoteOf(strings.TrimSpace(line))
		if !ok {
			continue
		}
		owner, name, gh := a.Repo.RemoteRepo(r)
		if !gh || seenRepo[owner+"/"+name] {
			continue
		}
		seenRepo[owner+"/"+name] = true
		remotes = append(remotes, r)
	}
	return remotes
}

// Holds reports whether remote's tracking branches contain sha.
func (a *App) Holds(remote, sha string) bool {
	out, err := a.Repo.Run("branch", "-r", "--contains", sha, "--list", remote+"/*")
	return err == nil && strings.TrimSpace(out) != ""
}

// ScanRange is the secrets range for a push of sha that the remote had at remoteSha (zeros or empty for a new
// branch): <remote sha>..sha, else <remote>/<default>..sha when that resolves, else sha's whole history (an
// empty repo, or no <remote>/HEAD). Never an empty scan.
func (a *App) ScanRange(sha, remote, remoteSha string) string {
	if remoteSha != "" && !git.IsZero(remoteSha) && a.Repo.HasCommit(remoteSha) {
		return remoteSha + ".." + sha
	}
	if remote != "" {
		base := remote + "/" + a.DefaultBranch(remote)
		if _, err := a.Repo.Run("rev-parse", "--verify", "--quiet", "--end-of-options", base+"^{commit}"); err == nil {
			return base + ".." + sha
		}
	}
	return sha
}

func versionOK(have, min string) bool {
	return min == "" || strings.HasSuffix(have, "-dev") || semver.Compare("v"+have, "v"+min) >= 0
}

func (a *App) github(ctx context.Context) (*github.Client, error) {
	if a.GitHub != nil {
		return a.GitHub, nil
	}
	base, err := github.APIBaseFromEnv() // another API endpoint: tests, or GitHub Enterprise Server's /api/v3
	if err != nil {
		return nil, err
	}
	tok, err := github.TokenContext(ctx)
	if err != nil {
		return nil, err
	}
	a.GitHub = &github.Client{Token: tok, BaseURL: base}
	return a.GitHub, nil
}

// Attest posts success for sha to remote's GitHub repo if the records allow it (design §6.4). The check and the
// post happen under the sha's posting lock, so a failure posted meanwhile can't be overtaken by this success. After
// the post it waits for the verify run to finish, so it can rerun it.
func (a *App) Attest(ctx context.Context, sha, remote string) (posted bool, why string, err error) {
	return a.attest(ctx, sha, remote, true, false)
}

// attest is Attest. waiting says whether the repair afterwards waits for the verify run (the git hook does not).
// leavePosted is the hook's: once it holds the posting lock it looks at the posted mark again and posts nothing for a
// sha that is marked, because the hub, or another hook, posted it while this one waited for the lock.
func (a *App) attest(ctx context.Context, sha, remote string, waiting, leavePosted bool) (posted bool, why string, err error) {
	owner, name, ok := a.Repo.RemoteRepo(remote)
	if !ok {
		return false, "", fmt.Errorf("remote %s is not a github.com repository", remote)
	}
	c, err := a.Config(sha)
	if err != nil {
		return false, "", err
	}
	tree, err := a.Repo.Tree(sha)
	if err != nil {
		return false, "", err
	}
	gh, err := a.github(ctx)
	if err != nil {
		return false, "", err
	}
	err = a.Store.WithPostLock(sha, func() error {
		if leavePosted && a.Store.Posted(owner, name, sha) {
			return nil
		}
		latest, lerr := a.Store.LatestFull(sha)
		if lerr != nil {
			why = lerr.Error()
			return nil
		}
		var pass *record.Pass
		if latest != nil && latest.OK {
			// The pass must be the one this run vouches for, and cover the whole key: this tree, the digest
			// .idem.yml pins at this commit for its platform, and an idem version the commit accepts.
			if p := a.Store.ReadPass(sha); p != nil && p.Tree == tree && p.Image.Digest != "" &&
				p.Image.Digest == latest.Digest && p.Image.Platform == latest.Platform && latest.Tree == tree &&
				c.Image.Platforms[p.Image.Platform] == p.Image.Digest && versionOK(p.Idem, c.Idem) {
				pass = p
			}
		}
		okay, reason := record.CanAttest(latest, pass, a.Now(), c.AttestWindow)
		if !okay {
			why = reason
			return nil
		}
		desc := status.Format(status.Attestation{OK: true, Tree: tree, Platform: pass.Image.Platform, Version: pass.Idem,
			Seconds: int(time.Duration(pass.DurationMs) * time.Millisecond / time.Second), Reused: shortReuse(pass, sha)})
		if err := gh.PostStatus(ctx, owner, name, sha, "success", desc, status.Context); err != nil {
			return err
		}
		posted, why = true, desc
		_ = a.Store.MarkPosted(owner, name, sha, a.Now())
		return nil
	})
	if err != nil || !posted {
		return false, why, err
	}
	a.repairCI(ctx, owner, name, sha, waiting)
	return true, why, nil
}

func shortReuse(p *record.Pass, sha string) string {
	if p.ReusedFrom == "" || p.ReusedFrom == sha {
		return ""
	}
	return p.ReusedFrom[:7]
}

// PostFailure posts the idem failure status for sha, so a later failure supersedes an earlier success (§7.1).
func (a *App) PostFailure(ctx context.Context, sha, remote, tree string, failed []string) error {
	owner, name, ok := a.Repo.RemoteRepo(remote)
	if !ok {
		return nil
	}
	gh, err := a.github(ctx)
	if err != nil {
		return err
	}
	if len(failed) == 0 {
		failed = []string{"aborted"}
	}
	desc := status.Format(status.Attestation{Tree: tree, Failed: failed})
	return a.Store.WithPostLock(sha, func() error {
		a.Store.ClearPosted(sha)
		return gh.PostStatus(ctx, owner, name, sha, "failure", desc, status.Context)
	})
}

// How long repairCI waits for a verify run to finish, and how often it looks. A run that was in progress when the
// pass was posted concludes (as failed) seconds to tens of seconds later.
const (
	defaultRepairWait = 2 * time.Minute
	defaultRepairPoll = 5 * time.Second
)

// repairCI reruns failed pull_request and pull_request_target runs of the workflow holding the verify step, and names failed push
// runs (rerunning those may deploy). With waiting, it first waits up to two minutes for queued and running runs of
// that workflow to finish: a run still in progress has no conclusion yet, and would be missed. The git hook does not
// wait: git is held up until it returns, and only the hub posts a pending that fails a run before the pass.
func (a *App) repairCI(ctx context.Context, owner, name, sha string, waiting bool) {
	gh, err := a.github(ctx)
	if err != nil {
		return
	}
	a.repairRuns(ctx, gh, owner, name, sha, a.VerifyWorkflow(sha), waiting)
}

// RepairCI is what the hub does after it posts a pass: wait for the verify run of sha to finish, then rerun it if it
// failed. It blocks for up to two minutes, so the hub calls it in its own goroutine. It uses App.GitHub when set.
func (a *App) RepairCI(ctx context.Context, owner, name, sha string) {
	a.repairCI(ctx, owner, name, sha, true)
}

func (a *App) repairRuns(ctx context.Context, gh *github.Client, owner, name, sha, workflow string, waiting bool) {
	wait, poll, now, sleep := a.repairWait, a.repairPoll, a.Now, a.sleep
	if wait <= 0 {
		wait = defaultRepairWait
	}
	if poll <= 0 {
		poll = defaultRepairPoll
	}
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		}
	}
	// The polls stop at the deadline, a slow request included. The reruns below use the caller's ctx. The timeout is a
	// poll longer than the deadline, so the deadline check below fires first when requests are quick.
	pollCtx := ctx
	if waiting {
		var cancel context.CancelFunc
		pollCtx, cancel = context.WithTimeout(ctx, wait+poll)
		defer cancel()
	}
	deadline := now().Add(wait)
	stillRunning := func() {
		fmt.Fprintf(a.Out, "%s is still running after %s: not rerunning it; rerun it yourself if it fails\n", workflow, wait)
	}
	var runs []github.Run
	for seen := false; ; {
		got, err := gh.RunsForCommit(pollCtx, owner, name, sha)
		if err != nil {
			if !seen {
				fmt.Fprintf(a.Out, "could not check ci runs: %v\n", err)
				return
			}
			if ctx.Err() == nil && pollCtx.Err() != nil {
				stillRunning() // a poll that outlived the wait
			} else {
				fmt.Fprintf(a.Out, "could not check ci runs: %v\n", err)
			}
			break // act on the last list: a failed run in it still needs its rerun
		}
		runs, seen = got, true
		if !waiting || !activeRun(runs, workflow) || ctx.Err() != nil {
			break
		}
		left := deadline.Sub(now())
		if left <= 0 {
			stillRunning()
			break
		}
		sleep(pollCtx, min(poll, left))
	}
	rerun, push := github.SelectRerun(runs, workflow)
	for _, r := range rerun {
		if err := gh.RerunFailed(ctx, owner, name, r.ID); err == nil {
			fmt.Fprintf(a.Out, "reran failed %s run %d\n", r.Path, r.ID)
		}
	}
	for _, r := range push {
		fmt.Fprintf(a.Out, "%s run %d (push) failed. Rerunning it may deploy: `gh run rerun %d --failed --repo %s/%s`, when you mean to.\n", r.Path, r.ID, r.ID, owner, name)
	}
}

func activeRun(runs []github.Run, workflow string) bool {
	return slices.ContainsFunc(runs, func(r github.Run) bool { return r.Path == workflow && r.Active() })
}

// VerifyWorkflow is the workflow file of sha's tree that uses the idem verify action (the workflow whose failed
// pull_request and pull_request_target runs a post may rerun); ci.yml when none is found.
func (a *App) VerifyWorkflow(sha string) string {
	list, err := a.Repo.Run("ls-tree", "--name-only", "--end-of-options", sha, ".github/workflows/")
	if err == nil {
		fsys := a.Repo.TreeFS(sha)
		for _, p := range strings.Split(list, "\n") {
			if !strings.HasSuffix(p, ".yml") && !strings.HasSuffix(p, ".yaml") {
				continue
			}
			if b, err := fs.ReadFile(fsys, p); err == nil && strings.Contains(string(b), "koficodedat/idem/verify") {
				return p
			}
		}
	}
	return ".github/workflows/ci.yml"
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// GitHubStatus is the newest idem status on sha in remote's GitHub repo, or nil.
func (a *App) GitHubStatus(ctx context.Context, sha, remote string) (*github.Status, error) {
	owner, name, ok := a.Repo.RemoteRepo(remote)
	if !ok {
		return nil, nil
	}
	gh, err := a.github(ctx)
	if err != nil {
		return nil, err
	}
	all, err := gh.Statuses(ctx, owner, name, sha)
	if err != nil {
		return nil, err
	}
	var newest *github.Status
	for i := range all {
		s := all[i]
		if s.Context != status.Context {
			continue
		}
		if newest == nil || s.CreatedAt.After(newest.CreatedAt) || (s.CreatedAt.Equal(newest.CreatedAt) && s.ID > newest.ID) {
			newest = &all[i]
		}
	}
	return newest, nil
}
