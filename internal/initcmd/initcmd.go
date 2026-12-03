// Package initcmd is `idem init` (design §5): detect the repo and write .idem.yml, .idem/Dockerfile and the
// image workflow, then say what to set up by hand.
package initcmd

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/imageinputs"
)

//go:embed templates/*.tmpl
var templates embed.FS

// Repo-controlled values are validated before they reach a Dockerfile, YAML or shell line.
var (
	packageManagerRe = regexp.MustCompile(`^pnpm@\d+\.\d+\.\d+(\+sha(1|224|256|384|512)\.[0-9a-f]+)?$`)
	branchRe         = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	tzRe             = regexp.MustCompile(`^[A-Za-z0-9_+/-]+$`)
	safeRunRe        = regexp.MustCompile(`^[ -~]+$`) // printable ASCII, one line
)

// NodeDigests pins the node base images init knows, by index digest. Unknown versions are an error with the
// command that finds the digest.
var NodeDigests = map[string]string{
	"24.19.0": "sha256:4196d66a565c6f195728d9952f161f4adfe2ad753052a08b7ec7f1c5a6bda42b",
}

// Detected is what init learned from the repo.
type Detected struct {
	Owner, Repo    string
	DefaultBranch  string
	Node           string
	NodeDigest     string
	PackageManager string // "pnpm@12.18.0"
	Playwright     string // resolved @playwright/test version, "" when absent
	Scripts        map[string]string
	FromCI         []string
	TZ             string
}

// Job is one generated job.
type Job struct {
	Name, Needs, Run, Outputs string
	E2E                       bool
}

// Detect reads the repo at root.
func Detect(root, owner, repo, defaultBranch string) (*Detected, error) {
	d := &Detected{Owner: owner, Repo: repo, DefaultBranch: defaultBranch, TZ: hostTZ()}
	if _, err := os.Stat(filepath.Join(root, imageinputs.Lockfile)); err != nil {
		return nil, errors.New("no pnpm-lock.yaml: idem init knows pnpm repos so far (write .idem.yml by hand for others)")
	}
	nvmrc, err := os.ReadFile(filepath.Join(root, ".nvmrc"))
	if err != nil {
		return nil, errors.New("no .nvmrc: init pins the Node version from it")
	}
	d.Node = strings.TrimPrefix(strings.TrimSpace(string(nvmrc)), "v")
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(d.Node) {
		return nil, fmt.Errorf(".nvmrc says %q: init needs an exact version like 24.19.0", d.Node)
	}
	var ok bool
	if d.NodeDigest, ok = NodeDigests[d.Node]; !ok {
		return nil, fmt.Errorf("no pinned digest for node:%s-bookworm yet: find it with `docker buildx imagetools inspect --raw node:%s-bookworm | shasum -a 256` and add it to the Dockerfile", d.Node, d.Node)
	}
	var pkg struct {
		PackageManager string            `json:"packageManager"`
		Scripts        map[string]string `json:"scripts"`
	}
	b, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil, fmt.Errorf("package.json: %w", err)
	}
	d.PackageManager, d.Scripts = pkg.PackageManager, pkg.Scripts
	if !packageManagerRe.MatchString(d.PackageManager) {
		return nil, fmt.Errorf("package.json packageManager is %q: init needs pnpm@<x.y.z> (optionally +sha<n>.<hex>)", d.PackageManager)
	}
	if !branchRe.MatchString(defaultBranch) {
		return nil, fmt.Errorf("default branch %q has characters init won't put in a workflow", defaultBranch)
	}
	if !tzRe.MatchString(d.TZ) {
		d.TZ = "UTC"
	}
	lock, _ := os.ReadFile(filepath.Join(root, imageinputs.Lockfile))
	if v, err := imageinputs.RootVersion(lock, "@playwright/test"); err == nil {
		d.Playwright = v
	}
	d.FromCI = ciRunSteps(filepath.Join(root, ".github", "workflows", "ci.yml"))
	return d, nil
}

func hostTZ() string {
	if tz := os.Getenv("TZ"); tz != "" {
		return tz
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if i := strings.Index(target, "zoneinfo/"); i >= 0 {
			return target[i+len("zoneinfo/"):]
		}
	}
	if name := time.Now().Location().String(); name != "Local" {
		return name
	}
	return "UTC"
}

// ciRunSteps lists the plain `run:` steps of a workflow (for reference comments).
func ciRunSteps(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if yaml.Unmarshal(b, &wf) != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, j := range wf.Jobs {
		for _, s := range j.Steps {
			line := strings.TrimSpace(s.Run)
			if line == "" || !safeRunRe.MatchString(line) || seen[line] {
				continue
			}
			seen[line] = true
			out = append(out, line)
		}
	}
	return out
}

// jobs builds today's T1 order from the package scripts: check → typecheck → unit → build → e2e, plus any
// script named test:sim or sim after unit.
func (d *Detected) jobs() []Job {
	var jobs []Job
	prev := "install"
	add := func(name, run string, j Job) {
		j.Name, j.Needs, j.Run = name, prev, run
		jobs = append(jobs, j)
		prev = name
	}
	if _, ok := d.Scripts["check"]; ok {
		add("check", "pnpm run check", Job{})
	} else if _, ok := d.Scripts["lint"]; ok {
		add("lint", "pnpm run lint", Job{})
	}
	if _, ok := d.Scripts["typecheck"]; ok {
		add("typecheck", "pnpm run typecheck", Job{})
	}
	if _, ok := d.Scripts["test"]; ok {
		add("unit", "pnpm test", Job{})
	}
	for _, s := range []string{"test:sim", "sim"} {
		if _, ok := d.Scripts[s]; ok {
			add("sim", "pnpm run "+s, Job{})
			break
		}
	}
	if _, ok := d.Scripts["build"]; ok {
		add("build", "pnpm build", Job{Outputs: "dist/"})
	}
	if d.Playwright != "" {
		run := "pnpm exec playwright test"
		// A repo's own `playwright test …` script keeps its flags (alpha's --trace off); anything else (a
		// wrapper script) is replaced by plain playwright, which idem's lock and container already cover.
		if e2e := d.Scripts["e2e"]; strings.HasPrefix(e2e, "playwright test") && safeRunRe.MatchString(e2e) && !strings.ContainsAny(e2e, ";&|`$<>") {
			run = "pnpm exec " + e2e
		}
		// The worker count follows the job's CPU weight (IDEM_CPUS, set when the scheduler enforces), not a fixed
		// number; 2 is the fallback when it is not set. A repo's own --workers wins.
		if !strings.Contains(run, "--workers") {
			run += ` --workers "${IDEM_CPUS:-2}"`
		}
		add("e2e", run, Job{E2E: true})
	}
	return jobs
}

// Files renders every file init writes, keyed by repo-relative path.
func (d *Detected) Files(minIdem, idemActionSha, idemVersion string) (map[string][]byte, error) {
	data := map[string]any{
		"MinIdem": minIdem, "ImageRef": "ghcr.io/" + strings.ToLower(d.Owner) + "/" + strings.ToLower(d.Repo) + "-ci",
		"InputFiles": []string{".idem/Dockerfile", ".nvmrc"}, "PackageManager": d.PackageManager,
		"Playwright": d.Playwright, "TZ": d.TZ, "Jobs": d.jobs(), "FromCI": d.FromCI,
		"Node": d.Node, "NodeDigest": d.NodeDigest, "DefaultBranch": d.DefaultBranch,
		"IdemActionSha": idemActionSha, "IdemVersion": idemVersion,
	}
	funcs := template.FuncMap{"join": strings.Join, "yaml": func(s string) string {
		b, _ := json.Marshal(s) // a JSON string is a valid YAML double-quoted scalar
		return string(b)
	}}
	out := map[string][]byte{}
	for path, tmpl := range map[string]string{
		config.FileName:                    "idem.yml.tmpl",
		".idem/Dockerfile":                 "Dockerfile.tmpl",
		".github/workflows/idem-image.yml": "idem-image.yml.tmpl",
	} {
		src, err := fs.ReadFile(templates, "templates/"+tmpl)
		if err != nil {
			return nil, err
		}
		t, err := template.New(tmpl).Funcs(funcs).Option("missingkey=error").Parse(string(src))
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := t.Execute(&buf, data); err != nil {
			return nil, fmt.Errorf("%s: %w", tmpl, err)
		}
		out[path] = buf.Bytes()
	}
	if _, err := config.Parse(out[config.FileName]); err != nil {
		return nil, fmt.Errorf("generated %s doesn't parse: %w", config.FileName, err)
	}
	return out, nil
}

// Guidance is what init prints after writing: the steps idem never takes itself.
func (d *Detected) Guidance(idemActionSha, idemVersion string) string {
	return fmt.Sprintf(`Next, by hand (idem changes no GitHub settings):

1. Add the verify step as the last step of the required ci job in .github/workflows/ci.yml:

     permissions:
       contents: read
       statuses: read
       pull-requests: read
     steps:
       - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
         with:
           ref: ${{ github.event.pull_request.head.sha || github.sha }}
           persist-credentials: false
       - uses: koficodedat/idem/verify@%[1]s # v%[2]s
         env:
           GH_TOKEN: ${{ github.token }}
           IDEM_TRUSTED: ${{ vars.IDEM_TRUSTED }}

2. Ruleset on %[3]s: require the "idem" status next to "ci", and "require branches to be up to date".
3. CODEOWNERS: own /.github/workflows/, /.github/CODEOWNERS, /.idem/ and /.idem.yml; require code-owner review.
4. Org repo? Set the repository variable IDEM_TRUSTED to the logins whose machines may attest.
5. Merge the image workflow first; when it has built, run `+"`idem image bump`"+`, commit .idem.yml, push.
`, idemActionSha, idemVersion, d.DefaultBranch)
}
