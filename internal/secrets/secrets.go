// Package secrets is the `uses: idem/secrets` built-in (design §4.6): gitleaks over the pushed commits, from an
// image pinned here, with the repository's git data mounted read-only.
package secrets

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
)

// Image is gitleaks v8.30.1, pinned by index digest.
const Image = "ghcr.io/gitleaks/gitleaks@sha256:c00b6bd0aeb3071cbcb79009cb16a60dd9e0a7c60e2be9ab65d25e6bc8abbb7f"

// Scan options.
type Scan struct {
	Docker *docker.CLI
	Repo   *git.Repo
	Sha    string            // the commit whose .gitleaks.toml (with.config) is used
	Ranges []string          // git log ranges, one gitleaks run each
	With   map[string]string // step `with:`; only "config" is known
	Labels map[string]string
	Name   string // container name prefix
}

// A range is <base>..<sha>, or a bare sha for its whole history (when there is no base to scan against).
var rangeRe = regexp.MustCompile(`^([0-9A-Za-z/_.-]+\.\.)?[0-9a-f]{40,64}$`)

// Run scans every range; it returns 0 when nothing is found, gitleaks' exit code otherwise.
func (s Scan) Run(ctx context.Context, log io.Writer) (int, error) {
	for k := range s.With {
		if k != "config" {
			return -1, fmt.Errorf("idem/secrets: unknown with.%s (known: config)", k)
		}
	}
	if len(s.Ranges) == 0 {
		fmt.Fprintln(log, "idem/secrets: no commits to scan")
		return 0, nil
	}
	if !s.Docker.HasImage(ctx, Image) {
		if err := s.Docker.Pull(ctx, Image, log); err != nil {
			return -1, err
		}
	}
	// The common git dir holds every worktree's git dir (worktrees/<name>), so one read-only mount at its host
	// path serves the main checkout and linked worktrees alike.
	common := s.Repo.CommonDir
	mounts := []docker.Mount{{Source: common, Target: common}}
	args := []string{"gitleaks", "git", "--redact", "--no-banner", "--exit-code", "1"}
	if cfg := s.With["config"]; cfg != "" {
		data, err := fs.ReadFile(s.Repo.TreeFS(s.Sha), cfg)
		if err != nil {
			return -1, fmt.Errorf("idem/secrets: with.config %s: %w", cfg, err)
		}
		f, err := os.CreateTemp("", "idem-gitleaks-*.toml")
		if err != nil {
			return -1, err
		}
		defer os.Remove(f.Name())
		if _, err := f.Write(data); err != nil {
			f.Close()
			return -1, err
		}
		f.Close()
		mounts = append(mounts, docker.Mount{Source: f.Name(), Target: "/etc/idem/gitleaks.toml"})
		args = append(args, "--config", "/etc/idem/gitleaks.toml")
	}
	for i, r := range s.Ranges {
		if !rangeRe.MatchString(r) {
			return -1, fmt.Errorf("idem/secrets: refusing range %q", r)
		}
		// gitleaks treats an unknown revision as an empty scan and passes; both ends must resolve first.
		revs := []string{r}
		if base, tip, ok := strings.Cut(r, ".."); ok {
			revs = []string{base, tip}
		}
		for _, rev := range revs {
			if _, err := s.Repo.Run("rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}"); err != nil {
				return -1, fmt.Errorf("idem/secrets: %s does not resolve to a commit here (fetch it, or scan another range)", rev)
			}
		}
		var quoted []string
		for _, a := range append(args, "--log-opts="+r, common) {
			quoted = append(quoted, shQuote(a))
		}
		script := strings.Join(quoted, " ")
		spec := docker.RunSpec{
			Name: fmt.Sprintf("%s-secrets-%d", s.Name, i), Image: Image, Script: script, NetNone: true,
			Env: map[string]string{
				"GIT_DIR":                common,
				"GIT_NO_REPLACE_OBJECTS": "1", // scan the commits as they are, not local replacements
				"GIT_CONFIG_COUNT":       "1",
				"GIT_CONFIG_KEY_0":       "safe.directory",
				"GIT_CONFIG_VALUE_0":     "*",
			},
			Mounts: mounts, Labels: s.Labels,
		}
		code, err := s.Docker.Run(ctx, spec, log)
		_ = s.Docker.Remove(context.WithoutCancel(ctx), []string{spec.Name}, nil)
		if err != nil || code != 0 {
			return code, err
		}
	}
	return 0, nil
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
