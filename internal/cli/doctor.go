package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/userconfig"
	"github.com/koficodedat/idem/internal/version"
)

func newCache() *cobra.Command {
	c := &cobra.Command{Use: "cache", Short: "Manage idem's install caches"}
	c.AddCommand(&cobra.Command{
		Use:   "clear",
		Short: "Remove this machine's install cache volumes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			out, err := exec.CommandContext(cmd.Context(), "docker", "volume", "ls", "-q", "--filter", "label=idem.cache", "--filter", "label=idem.host="+a.Docker.Host).Output()
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: fmt.Errorf("listing volumes: %w", err)}
			}
			vols := strings.Fields(string(out))
			if err := a.Docker.Remove(cmd.Context(), nil, vols); err != nil {
				return &ExitError{Code: ExitFailed, Err: err}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "removed %d cache volume(s)\n", len(vols))
			return nil
		},
	})
	return c
}

type check struct {
	ok      bool
	note    bool // a note: neither a pass nor a problem
	what    string
	problem string
	fix     string
}

func newDoctor() *cobra.Command {
	var pull bool
	c := &cobra.Command{
		Use:   "doctor",
		Short: "Check this machine and repo for idem, with one fix per problem",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			checks := doctorChecks(ctx, a, pull, cmd)
			bad := 0
			for _, c := range checks {
				if !c.ok {
					bad++
				}
				fmt.Fprint(cmd.OutOrStdout(), checkLine(c))
			}
			if bad > 0 {
				return &ExitError{Code: ExitFailed, Err: fmt.Errorf("%d problem(s)", bad)}
			}
			fmt.Fprintln(cmd.OutOrStdout(), "all good")
			return nil
		},
	}
	c.Flags().BoolVar(&pull, "pull", false, "also pull the gate image")
	return c
}

// checkLine is how doctor prints a check: a pass with a check mark, a note without one, a problem with its fix.
func checkLine(c check) string {
	switch {
	case c.note:
		return fmt.Sprintf("  note: %s\n", c.what)
	case c.ok:
		return fmt.Sprintf("  ✓ %s\n", c.what)
	}
	return fmt.Sprintf("  ✗ %s: %s\n      → %s\n", c.what, c.problem, c.fix)
}

func doctorChecks(ctx context.Context, a *app.App, pull bool, cmd *cobra.Command) []check {
	var out []check
	add := func(ok bool, what, problem, fix string) {
		out = append(out, check{ok: ok, what: what, problem: problem, fix: fix})
	}

	platform, derr := a.Docker.ServerPlatform(ctx)
	dctx, _ := a.Docker.Context(ctx)
	add(derr == nil, "container runtime ("+dctx+", "+platform+")", fmt.Sprint(derr),
		"start Docker Desktop, OrbStack or Colima (any Docker-API runtime)")

	head, herr := a.Repo.Head()
	cfg, cerr := a.Config(head)
	if herr != nil || cerr != nil {
		fix := "run `idem init`, commit .idem.yml"
		if errors.Is(cerr, app.ErrTooOld) {
			fix = "brew upgrade koficodedat/tap/idem"
		}
		add(false, ".idem.yml at HEAD", fmt.Sprint(cerr), fix)
	} else {
		add(true, ".idem.yml at HEAD", "", "")
		if note := weightCPUNote(cfg); note != "" {
			out = append(out, check{ok: true, note: true, what: note})
		}
		if note := minimumNote(cfg); note != "" {
			out = append(out, check{ok: true, note: true, what: note})
		}
		for _, note := range workflowPinNotes(a.Repo.Dir, cfg.Idem) {
			out = append(out, check{ok: true, note: true, what: note})
		}
		verr := a.CheckVersion(cfg)
		add(verr == nil, "idem "+version.Version+" meets the repo's minimum "+cfg.Idem, fmt.Sprint(verr), "brew upgrade koficodedat/tap/idem")
		if !cfg.Image.Pinned() {
			add(false, "gate image pinned", "no image digests in .idem.yml", "run the image workflow, then `idem image bump`")
		} else if derr == nil {
			digest, ok := cfg.Image.Platforms[platform]
			add(ok, "image pinned for "+platform, "only "+fmt.Sprint(cfg.Image.Platforms), "build the image for "+platform+" too, then `idem image bump`")
			if ok {
				ref := cfg.Image.Ref + "@" + digest
				have := a.Docker.HasImage(ctx, ref)
				if !have && pull {
					_, perr := a.PullImage(ctx, head, cmd.ErrOrStderr())
					have = perr == nil
				}
				add(have, "gate image pulled", ref+" is not on this machine", "idem image pull (or idem doctor --pull)")
			}
		}
	}

	uc, uerr := userconfig.LoadDefault()
	if uerr != nil {
		add(false, "user config (~/.config/idem/config.yml)", uerr.Error(), "fix or remove the file; the defaults apply meanwhile")
		uc = userconfig.Defaults()
	}
	// Checked in every mode: `scheduler: off` only drops the container limits, and runs that go through the hub are
	// measured and queued on those measurements all the same.
	merr := writable(a.MetricsDir())
	add(merr == nil, fmt.Sprintf("machine scheduler: %s, ceiling %.0f%% (measurements in %s)", uc.Scheduler, uc.Ceiling, a.MetricsDir()),
		fmt.Sprint(merr), "make "+a.MetricsDir()+" writable")

	for _, note := range stuckHolderNotes(time.Now(), a.Docker) {
		out = append(out, check{ok: true, note: true, what: note})
	}

	hooks := a.CheckHooks()
	add(hooks.Problem == "", "git hooks installed (core.hooksPath="+hooks.Path+")", hooks.Problem, "run `idem init` (or `idem hooks install`) in this checkout")
	if hooks.Problem == "" && hooks.NoRefTx {
		out = append(out, check{ok: true, note: true, what: "no reference-transaction hook in " + hooks.Path + ": a push is gated, but the status is posted by `idem attest`, not by the push"})
	}

	_, terr := github.Token()
	add(terr == nil, "GitHub login", fmt.Sprint(terr), "gh auth login")

	remotes, _ := a.Repo.Run("remote")
	for _, r := range strings.Fields(remotes) {
		owner, name, ok := a.Repo.RemoteRepo(r)
		if ok {
			add(true, "remote "+r+" → github.com/"+owner+"/"+name+" gets the idem status", "", "")
		} else {
			add(true, "remote "+r+" is not on GitHub: pushes there run the gates but post no status", "", "")
		}
	}
	if a.HubEnabled() {
		out = append(out, hubChecks(ctx, defaultHubDoctorEnv(a.Repo.Dir))...)
	}
	return out
}

// weightCPUNote is the doctor's note when a job still sets weight.cpu, which 0.4 reads and ignores.
func weightCPUNote(cfg *config.Config) string {
	var names []string
	for _, name := range cfg.JobOrder {
		if j := cfg.Jobs[name]; j != nil && j.Weight != nil && j.Weight.CPU > 0 {
			names = append(names, name)
		}
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return "job " + names[0] + " sets weight.cpu, which idem 0.4 ignores; set heavy: true on a heavy job"
	}
	return "jobs " + strings.Join(names, ", ") + " set weight.cpu, which idem 0.4 ignores; set heavy: true on a heavy job"
}

// writable reports whether files can be created in dir (made if missing).
func writable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}
