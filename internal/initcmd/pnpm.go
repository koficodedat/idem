package initcmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/imageinputs"
)

var (
	packageManagerRe = regexp.MustCompile(`^pnpm@\d+\.\d+\.\d+(\+sha(1|224|256|384|512)\.[0-9a-f]+)?$`)
	exactNodeRe      = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	semverRe         = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	fromNodeRe       = regexp.MustCompile(`(?m)^FROM node:(\d+\.\d+\.\d+)-bookworm@sha256:[0-9a-f]{64}\s*$`)
	argPMRe          = regexp.MustCompile(`(?m)^ARG PACKAGE_MANAGER=(\S+)\s*$`)
	argPWRe          = regexp.MustCompile(`(?m)^ARG PLAYWRIGHT_VERSION=(\S+)\s*$`)
)

// NodeDigests pins the node base images init knows, by index digest. Unknown versions are an error with the
// command that finds the digest.
var NodeDigests = map[string]string{
	"24.19.0": "sha256:4196d66a565c6f195728d9952f161f4adfe2ad753052a08b7ec7f1c5a6bda42b",
}

// pnpm is the profile for a repo with a pnpm-lock.yaml at its root: Node from .nvmrc, pnpm from packageManager,
// Playwright from the lockfile, and a job chain built from the package scripts. It is the only thing init wrote
// before profiles existed, so its output must stay byte-identical (testdata/golden).
type pnpm struct{}

func (pnpm) Name() string { return "pnpm" }

func (pnpm) Detect(root fs.FS) (Match, error) {
	m := Match{Markers: []string{imageinputs.Lockfile}}
	if _, err := fs.Stat(root, imageinputs.Lockfile); err == nil {
		m.Found, m.Evidence = true, m.Markers
	}
	return m, nil
}

// pnpmFacts is what the pnpm profile learns from the repo.
type pnpmFacts struct {
	Node, NodeDigest string
	PackageManager   string // "pnpm@12.18.0"
	Playwright       string // resolved @playwright/test version, "" when absent
	Scripts          map[string]string
}

func (pnpm) Plan(root fs.FS, ctx Context) (*Plan, error) {
	f, err := readPnpm(root)
	if err != nil {
		return nil, err
	}
	df, err := renderTemplate("pnpm/Dockerfile.tmpl", f)
	if err != nil {
		return nil, err
	}
	script, err := fs.ReadFile(templates, "templates/pnpm/smoke.sh")
	if err != nil {
		return nil, err
	}
	in := config.Inputs{Files: []string{".idem/Dockerfile", ".nvmrc"}, PackageJSON: []string{"packageManager"}}
	if f.Playwright != "" {
		in.LockfilePackages = []string{"@playwright/test"}
	}
	return &Plan{
		Inputs:     in,
		Triggers:   []string{".nvmrc", "package.json", imageinputs.Lockfile},
		Lang:       "en_US.UTF-8",
		Jobs:       f.jobs(),
		Smoke:      Smoke{Name: "pnpm works as the job user without network, on both platforms", Script: string(script)},
		Dockerfile: df,
	}, nil
}

func readPnpm(root fs.FS) (*pnpmFacts, error) {
	f := &pnpmFacts{}
	lock, err := fs.ReadFile(root, imageinputs.Lockfile)
	if err != nil {
		return nil, errors.New("no pnpm-lock.yaml at the repository root")
	}
	nvmrc, err := fs.ReadFile(root, ".nvmrc")
	if err != nil {
		return nil, errors.New("no .nvmrc: init pins the Node version from it")
	}
	f.Node = strings.TrimPrefix(strings.TrimSpace(string(nvmrc)), "v")
	if !exactNodeRe.MatchString(f.Node) {
		return nil, fmt.Errorf(".nvmrc says %q: init needs an exact version like 24.19.0", f.Node)
	}
	var ok bool
	if f.NodeDigest, ok = NodeDigests[f.Node]; !ok {
		return nil, fmt.Errorf("no pinned digest for node:%s-bookworm yet: find it with `docker buildx imagetools inspect --raw node:%s-bookworm | shasum -a 256` and add it to the Dockerfile", f.Node, f.Node)
	}
	var pkg struct {
		PackageManager string            `json:"packageManager"`
		Scripts        map[string]string `json:"scripts"`
	}
	b, err := fs.ReadFile(root, "package.json")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil, fmt.Errorf("package.json: %w", err)
	}
	f.PackageManager, f.Scripts = pkg.PackageManager, pkg.Scripts
	if !packageManagerRe.MatchString(f.PackageManager) {
		return nil, fmt.Errorf("package.json packageManager is %q: init needs pnpm@<x.y.z> (optionally +sha<n>.<hex>)", f.PackageManager)
	}
	if f.Playwright, err = playwrightVersion(lock); err != nil {
		return nil, err
	}
	return f, nil
}

// playwrightVersion is the version of @playwright/test the lockfile resolves at the root, "" when there is none.
// It goes into a Dockerfile line, so anything but a plain semantic version is refused.
func playwrightVersion(lock []byte) (string, error) {
	v, err := imageinputs.RootVersion(lock, "@playwright/test")
	if err != nil {
		return "", nil
	}
	if !semverRe.MatchString(v) {
		return "", fmt.Errorf("%s: @playwright/test resolves to %q, which is not a version init will write into a Dockerfile (want x.y.z)", imageinputs.Lockfile, v)
	}
	return v, nil
}

// jobs builds today's T1 order from the package scripts: check → typecheck → unit → build → e2e, plus any
// script named test:sim or sim after unit.
func (f *pnpmFacts) jobs() []Job {
	jobs := []Job{{
		Name: "install", Network: true, Cache: []string{"/home/node/.local/share/pnpm/store"},
		Env: map[string]string{"npm_config_side_effects_cache": "false"},
		Run: "pnpm install --frozen-lockfile", Plain: true,
	}}
	prev := "install"
	add := func(name, run string, j Job) {
		j.Name, j.Needs, j.Run = name, []string{prev}, run
		jobs = append(jobs, j)
		prev = name
	}
	if _, ok := f.Scripts["check"]; ok {
		add("check", "pnpm run check", Job{})
	} else if _, ok := f.Scripts["lint"]; ok {
		add("lint", "pnpm run lint", Job{})
	}
	if _, ok := f.Scripts["typecheck"]; ok {
		add("typecheck", "pnpm run typecheck", Job{})
	}
	if _, ok := f.Scripts["test"]; ok {
		add("unit", "pnpm test", Job{})
	}
	for _, s := range []string{"test:sim", "sim"} {
		if _, ok := f.Scripts[s]; ok {
			add("sim", "pnpm run "+s, Job{})
			break
		}
	}
	if _, ok := f.Scripts["build"]; ok {
		add("build", "pnpm build", Job{Outputs: []string{"dist/"}})
	}
	if f.Playwright != "" {
		run := "pnpm exec playwright test"
		// A repo's own `playwright test …` script keeps its flags (alpha's --trace off); anything else (a
		// wrapper script) is replaced by plain playwright, which idem's lock and container already cover.
		if e2e := f.Scripts["e2e"]; strings.HasPrefix(e2e, "playwright test") && safeRunRe.MatchString(e2e) && !strings.ContainsAny(e2e, ";&|`$<>") {
			run = "pnpm exec " + e2e
		}
		// The worker count follows the job's CPU weight (IDEM_CPUS, set when the scheduler enforces), not a fixed
		// number; 2 is the fallback when it is not set. A repo's own --workers wins.
		if !strings.Contains(run, "--workers") {
			run += ` --workers "${IDEM_CPUS:-2}"`
		}
		add("e2e", run, Job{Exclusive: "e2e", Heavy: true, Timeout: "8m", Artifacts: []string{"test-results/", "playwright-report/"}})
	}
	return append(jobs, Job{
		Name: "audit", Live: true, Network: true, Needs: []string{"install"},
		Run: "pnpm audit --audit-level high", Plain: true,
	})
}

// CheckDockerfile verifies that the Dockerfile still bakes the versions the repo declares: node from .nvmrc, pnpm
// from packageManager, Playwright from the lockfile. Otherwise an image built from it would carry a new inputs
// hash while running old tools.
func (pnpm) CheckDockerfile(root fs.FS, df []byte) ([]string, error) {
	var problems []string
	nvmrc, err := fs.ReadFile(root, ".nvmrc")
	if err != nil {
		return nil, err
	}
	want := strings.TrimPrefix(strings.TrimSpace(string(nvmrc)), "v")
	if m := fromNodeRe.FindSubmatch(df); m == nil || string(m[1]) != want {
		got := "(no FROM node:<x.y.z>-bookworm@sha256:… line)"
		if m != nil {
			got = string(m[1])
		}
		problems = append(problems, fmt.Sprintf("Node: .nvmrc says %s, the Dockerfile builds %s", want, got))
	}
	pkgData, err := fs.ReadFile(root, "package.json")
	if err != nil {
		return nil, err
	}
	var pkg struct {
		PackageManager string `json:"packageManager"`
	}
	if err := json.Unmarshal(pkgData, &pkg); err != nil {
		return nil, fmt.Errorf("package.json: %w", err)
	}
	if m := argPMRe.FindSubmatch(df); m == nil || string(m[1]) != pkg.PackageManager {
		problems = append(problems, fmt.Sprintf("pnpm: packageManager says %s, the Dockerfile warms up %s", pkg.PackageManager, matchOr(m)))
	}
	lock, _ := fs.ReadFile(root, imageinputs.Lockfile)
	pw, err := playwrightVersion(lock)
	if err != nil {
		return nil, err
	}
	m := argPWRe.FindSubmatch(df)
	switch {
	case pw != "" && (m == nil || string(m[1]) != pw):
		problems = append(problems, fmt.Sprintf("Playwright: the lockfile resolves %s, the Dockerfile installs browsers for %s", pw, matchOr(m)))
	case pw == "" && m != nil:
		problems = append(problems, "Playwright: the Dockerfile installs browsers but the lockfile has no @playwright/test")
	}
	return problems, nil
}

func matchOr(m [][]byte) string {
	if m == nil {
		return "(none)"
	}
	return string(m[1])
}
