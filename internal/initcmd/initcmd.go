// Package initcmd is `idem init` (design §5): pick a profile for the repo, write .idem.yml, .idem/Dockerfile and
// the image workflow from its plan, then say what to set up by hand.
package initcmd

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/koficodedat/idem/internal/config"
)

//go:embed templates
var templates embed.FS

// Repo-controlled values are validated before they reach a Dockerfile, YAML or shell line.
var (
	branchRe  = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	tzRe      = regexp.MustCompile(`^[A-Za-z0-9_+/-]+$`)
	safeRunRe = regexp.MustCompile(`^[ -~]+$`) // printable ASCII, one line
)

// NewContext checks the values init takes from outside the repo's files and fills in the host's time zone.
func NewContext(owner, repo, defaultBranch, minIdem, actionSha, version string) (Context, error) {
	if !branchRe.MatchString(defaultBranch) {
		return Context{}, fmt.Errorf("default branch %q has characters init won't put in a workflow", defaultBranch)
	}
	tz := hostTZ()
	if !tzRe.MatchString(tz) {
		tz = "UTC"
	}
	return Context{Owner: owner, Repo: repo, DefaultBranch: defaultBranch, TZ: tz, MinIdem: minIdem, ActionSha: actionSha, Version: version}, nil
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
func ciRunSteps(root fs.FS) []string {
	b, err := fs.ReadFile(root, ".github/workflows/ci.yml")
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

// quote writes s as a YAML double-quoted scalar. A JSON string is one; `<`, `>` and `&` stay as they are so a
// shell line like `>&2` reads as written.
func quote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

var funcs = template.FuncMap{
	"join": strings.Join,
	"yaml": quote,
	"quoted": func(l []string) string {
		q := make([]string, len(l))
		for i, s := range l {
			q[i] = quote(s)
		}
		return strings.Join(q, ", ")
	},
	// indent puts n spaces before every non-empty line and drops trailing newlines.
	"indent": func(n int, s string) string {
		lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
		for i, l := range lines {
			if l != "" {
				lines[i] = strings.Repeat(" ", n) + l
			}
		}
		return strings.Join(lines, "\n")
	},
}

// renderTemplate executes the embedded template templates/<name>.
func renderTemplate(name string, data any) ([]byte, error) {
	src, err := fs.ReadFile(templates, "templates/"+name)
	if err != nil {
		return nil, err
	}
	t, err := template.New(name).Funcs(funcs).Option("missingkey=error").Parse(string(src))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return buf.Bytes(), nil
}

// Generate asks the profile for its plan and renders every file init writes, keyed by repo-relative path.
func Generate(p Profile, root fs.FS, ctx Context) (map[string][]byte, *Plan, error) {
	plan, err := p.Plan(root, ctx)
	if err != nil {
		return nil, nil, err
	}
	data := map[string]any{
		"MinIdem": ctx.MinIdem, "ImageRef": "ghcr.io/" + strings.ToLower(ctx.Owner) + "/" + strings.ToLower(ctx.Repo) + "-ci",
		"Inputs": plan.Inputs, "TZ": ctx.TZ, "Lang": plan.Lang, "Jobs": plan.Jobs, "FromCI": ciRunSteps(root),
		"Triggers": plan.Triggers, "Smoke": plan.Smoke, "DefaultBranch": ctx.DefaultBranch,
		"IdemActionSha": ctx.ActionSha, "IdemVersion": ctx.Version,
	}
	out := map[string][]byte{".idem/Dockerfile": plan.Dockerfile}
	for path, tmpl := range map[string]string{
		config.FileName:                    "idem.yml.tmpl",
		".github/workflows/idem-image.yml": "idem-image.yml.tmpl",
	} {
		if out[path], err = renderTemplate(tmpl, data); err != nil {
			return nil, nil, err
		}
	}
	if _, err := config.Parse(out[config.FileName]); err != nil {
		return nil, nil, fmt.Errorf("generated %s doesn't parse: %w", config.FileName, err)
	}
	return out, plan, nil
}

// Guidance is what init prints after writing: the steps idem never takes itself.
func Guidance(ctx Context, notes []string) string {
	var pre string
	if len(notes) > 0 {
		pre = strings.Join(notes, "\n") + "\n\n"
	}
	return pre + fmt.Sprintf(`Next, by hand (idem changes no GitHub settings):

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
`, ctx.ActionSha, ctx.Version, ctx.DefaultBranch)
}
