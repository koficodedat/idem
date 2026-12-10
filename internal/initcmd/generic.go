package initcmd

import (
	"io/fs"

	"github.com/koficodedat/idem/internal/config"
)

const genericName = "generic"

// debianDigest pins the generic profile's base image, debian:bookworm-slim, by index digest. Find the current one
// with `docker buildx imagetools inspect --raw debian:bookworm-slim | shasum -a 256`.
const debianDigest = "sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e"

// generic is the profile for a repo init has no profile for. It writes the skeleton and one placeholder job that
// fails on purpose: a placeholder that passed would post a green status that vouches for nothing.
type generic struct{}

func (generic) Name() string { return genericName }

// Detect always matches: it is what --profile generic and a repo with no known marker use.
func (generic) Detect(fs.FS) (Match, error) { return Match{Found: true}, nil }

func (generic) Plan(_ fs.FS, _ Context) (*Plan, error) {
	df, err := renderTemplate("generic/Dockerfile.tmpl", map[string]string{"Digest": debianDigest})
	if err != nil {
		return nil, err
	}
	script, err := fs.ReadFile(templates, "templates/generic/smoke.sh")
	if err != nil {
		return nil, err
	}
	return &Plan{
		Inputs: config.Inputs{Files: []string{".idem/Dockerfile"}},
		Lang:   "C.UTF-8",
		Jobs: []Job{{
			Name: "check",
			Run:  `echo "idem: no checks are defined yet. Replace this job in .idem.yml with your checks, and add what they need to .idem/Dockerfile." >&2; exit 1`,
		}},
		Smoke:      Smoke{Name: "the job user is not root, on both platforms", Script: string(script)},
		Dockerfile: df,
		Notes: []string{
			"No known language at the repository root, so init wrote a skeleton. The job `check` in .idem.yml fails on purpose:",
			"replace it with your repo's checks, and add what they need (compilers, tools) to .idem/Dockerfile.",
		},
	}, nil
}

// CheckDockerfile has nothing to compare: the generic Dockerfile bakes nothing the repo declares.
func (generic) CheckDockerfile(fs.FS, []byte) ([]string, error) { return nil, nil }
