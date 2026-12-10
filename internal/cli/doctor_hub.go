package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/connect"
	"github.com/koficodedat/idem/internal/hub/service"
	"github.com/koficodedat/idem/internal/lock"
)

// Thresholds of the run checks (plan 8): a final result that stays unposted this long, and a queue that stands still
// this long.
const (
	unpostedAfter = time.Hour
	stuckAfter    = 6 * time.Hour
)

// hubDoctorEnv is what the hub checks read from the machine. Tests replace it, so no real hub is asked.
type hubDoctorEnv struct {
	Platform service.Platform
	Tmp      string         // the system temp directory
	Opts     client.Options // how to reach the hub
	Repo     string         // a checkout of the repo being checked
	Now      func() time.Time
	// StateDir and LockDir are where the scheduler's files and the machine-wide locks are, and Alive says whether a
	// record's holder still is, for the old-store check (doctor_store.go). Alive may be nil.
	StateDir, LockDir string
	Alive             lock.Alive
}

func defaultHubDoctorEnv(repo string) hubDoctorEnv {
	o, _ := connect.Options() // a bad state dir shows up as a failed connection below
	return hubDoctorEnv{Platform: connect.Platform(), Tmp: os.TempDir(), Opts: o, Repo: repo, Now: time.Now,
		StateDir: app.StateDir(), LockDir: LockDir(), Alive: HolderAlive(&docker.CLI{})}
}

func problem(what, why, fix string) check { return check{what: what, problem: why, fix: fix} }
func good(what string) check              { return check{ok: true, what: what} }
func note(what string) check              { return check{ok: true, note: true, what: what} }

// hubChecks are doctor's checks for a repo that sends its pushes to the hub. Each is a pass, a note, or a problem
// with the command that fixes it. A hub that is down is one problem, never a crash: the checks that need it are
// skipped.
func hubChecks(ctx context.Context, env hubDoctorEnv) []check {
	out := serviceChecks(env)
	if env.StateDir != "" { // reads files only, so it does not need the hub
		out = append(out, oldStoreChecks(env)...)
	}
	c, res, err := client.Connect(ctx, env.Opts)
	if err != nil {
		return append(out, hubDownCheck(err))
	}
	out = append(out, good(fmt.Sprintf("hub answering (pid %d, idem %s)", res.Hello.PID, res.Hello.Version)))
	if res.Notice != "" {
		out = append(out, note(res.Notice+" (`idem hub restart` does it now)"))
	}
	out = append(out, selfChecks(res.Hello.Checks)...)
	out = append(out, leaseChecks(ctx, c)...)
	return append(out, runChecks(ctx, env, c)...)
}

// leaseChecks counts the leases the hub granted to an idem older than its own since it started: a lease-speaking idem that
// has not been upgraded along with the hub. It says nothing of idem 0.4 to 0.6, which never ask the hub for a lease; the
// old-store lines (oldStoreChecks) are what see those. A hub that does not know leases says nothing here.
func leaseChecks(ctx context.Context, c *client.Client) []check {
	l, err := c.Leases(ctx)
	if err != nil {
		return nil
	}
	old := 0
	var which []string
	for _, s := range l.Seen {
		if client.Older(s.Version, l.Hub) {
			old += s.Count
			which = append(which, fmt.Sprintf("%s: %d", s.Version, s.Count))
		}
	}
	if old == 0 {
		return nil
	}
	return []check{note(fmt.Sprintf("%d lease(s) since the hub started came from an idem older than the hub's %s (%s): upgrade that idem; `idem hub leases` has the list",
		old, l.Hub, strings.Join(which, ", ")))}
}

// serviceChecks look at the file that starts the hub at login: installed, and running a released idem.
func serviceChecks(env hubDoctorEnv) []check {
	path := env.Platform.FilePath()
	data, err := os.ReadFile(path)
	if err != nil {
		return []check{problem("hub service file", path+" is not installed, so the hub does not start at login", "idem hub install")}
	}
	bin, ok := service.BinaryOf(data)
	if !ok {
		return []check{problem("hub service file", path+" does not name an idem to run", "idem hub install")}
	}
	if err := service.RefuseTemp(bin, env.Tmp); err != nil {
		return []check{problem("hub service file", path+" runs "+bin+", a temporary build", "install a released idem, then `idem hub install`")}
	}
	if _, err := os.Stat(bin); err != nil {
		return []check{problem("hub service file", path+" runs "+bin+", which is not there", "idem hub install")}
	}
	return []check{good("hub service file runs " + bin)}
}

// hubDownCheck is the one problem a hub that does not answer makes.
func hubDownCheck(err error) check {
	var pe *client.ProtoError
	switch {
	case errors.As(err, &pe) && pe.Hub > pe.Client:
		return problem("hub answering", err.Error(), "brew upgrade koficodedat/tap/idem")
	case errors.As(err, &pe):
		return problem("hub answering", err.Error(), "idem hub restart")
	case client.IsDown(err) && isWedged(err):
		return problem("hub answering", "it accepts connections but does not answer: it is stuck", "idem hub restart")
	case client.IsDown(err):
		return problem("hub answering", "it is not running, so pushes in this repo are not gated and are cancelled", "idem hub start")
	}
	return problem("hub answering", err.Error(), "idem hub status, then idem hub logs")
}

func isWedged(err error) bool {
	var w *client.WedgedError
	return errors.As(err, &w)
}

// selfChecks turn the hub's own checks from hello into doctor lines.
func selfChecks(checks []api.Check) []check {
	var out []check
	for _, ck := range checks {
		what := "hub check " + ck.Name
		if ck.OK {
			out = append(out, good(what+optional(ck.Detail)))
			continue
		}
		out = append(out, problem(what, ck.Detail, selfCheckFix(ck.Name)))
	}
	return out
}

// selfCheckFix is the command that clears a failed self-check of the hub.
func selfCheckFix(name string) string {
	switch {
	case name == "dispatch-unknown":
		return "find the volume that hangs (`df` stops on it; a dead network mount under a repository or the state directory) and unmount or repair it. The hub reads again every 10 s"
	case name == "dispatch-docker":
		return "start Docker Desktop, OrbStack or Colima. The hub resumes by itself after two good checks (about 20 s)"
	case name == "dispatch-disk":
		return "free disk space (docker system prune, old worktrees). The hub resumes by itself when it is well over min-free-gib (25% more)"
	case name == "docker":
		return "start Docker Desktop, OrbStack or Colima, then `idem hub restart`"
	case name == "docker-context":
		return "make the shell and the hub use one Docker context (`docker context use <name>`), then `idem hub restart`"
	case name == "github-token":
		return "gh auth login, then `idem hub restart`"
	case name == "path":
		return "put the missing tool on the PATH in the hub's service file: `idem hub install`, then `idem hub restart`"
	case strings.Contains(name, "disk"):
		return "free disk space (docker system prune, old worktrees), then `idem hub restart`"
	}
	return "idem hub logs shows why; fix it, then `idem hub restart`"
}

// runChecks look at the post backlog and at this repo's runs for one that is stuck (plan 8: the risk behind failing
// closed is a run that never posts).
func runChecks(ctx context.Context, env hubDoctorEnv, c *client.Client) []check {
	health, herr := c.Health(ctx)
	runs, rerr := c.List(ctx, env.Repo, "")
	var out []check
	if herr == nil && health.Outbox > 0 {
		out = append(out, note(fmt.Sprintf("%d status post(s) wait to reach GitHub: normal until the commit is pushed; if it stays, run `gh auth status`, then `idem hub logs`", health.Outbox)))
	}
	if herr != nil || rerr != nil {
		return append(out, note("the hub did not list its runs, so stuck runs were not checked: `idem hub status`"))
	}
	now := env.Now()
	stuck := stuckRuns(runs, health, now)
	if len(stuck) == 0 {
		return append(out, good("no run of this repo is stuck"))
	}
	return append(out, stuck...)
}

// stuckRuns names the runs that wait on something that is not coming.
func stuckRuns(runs []api.Run, health api.Health, now time.Time) []check {
	var out []check
	for _, r := range runs {
		sha := r.Sha[:min(7, len(r.Sha))]
		switch {
		case r.State == api.StatePosting && r.Outcome != api.OutcomeNone && now.Sub(r.Ended) > unpostedAfter:
			out = append(out, problem("run "+r.ID+" ("+sha+")",
				fmt.Sprintf("it ended %s %s ago but its idem status is not posted: the merge stays blocked", r.Outcome, round(now.Sub(r.Ended))),
				"push "+sha+" if it is not on GitHub yet, then `gh auth status` and `idem hub logs`"))
		case r.State == api.StateQueued && health.Active == 0 && now.Sub(r.Submitted) > stuckAfter:
			out = append(out, problem("run "+r.ID+" ("+sha+")",
				fmt.Sprintf("it has been queued for %s with nothing running", round(now.Sub(r.Submitted))),
				"idem hub restart, then `idem hub logs`"))
		}
	}
	return out
}

func round(d time.Duration) string { return d.Round(time.Minute).String() }
