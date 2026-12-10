package initcmd

import (
	"io/fs"

	"github.com/koficodedat/idem/internal/config"
)

// Profile is one kind of repository init knows how to set up (design §5). Profiles are compiled in: what init
// writes is security-relevant (pinned digests, a workflow that pushes images, values from the repo kept out of
// Dockerfiles), so it is reviewed code and not a template directory. Profiles exist only at init time and in
// `idem image check`; nothing else in idem knows them, and .idem.yml has no `profile:` key.
type Profile interface {
	// Name is what --profile takes and what the Dockerfile's `# idem-profile:` line says.
	Name() string
	// Detect looks for the profile's root marker. It only looks: a marker that is there but unusable (a missing
	// .nvmrc, say) is Plan's error, so one broken profile cannot stop the others from being offered.
	Detect(root fs.FS) (Match, error)
	// Plan reads the repo and decides everything init writes. An error names what to fix.
	Plan(root fs.FS, ctx Context) (*Plan, error)
	// CheckDockerfile compares an init-written Dockerfile with the repo. problems are mismatches, one phrase each;
	// err means the check could not be made (an input file is missing or unreadable).
	CheckDockerfile(root fs.FS, dockerfile []byte) (problems []string, err error)
}

// Match is the result of Profile.Detect.
type Match struct {
	Found    bool
	Evidence []string // the files that made it a match, relative to the repo root
	Markers  []string // the root files the profile looks for, found or not, for the error when --profile names it in vain
}

// Plan is what a profile decides; Generate renders it into the files init writes.
type Plan struct {
	Inputs     config.Inputs // image.inputs
	Triggers   []string      // image workflow paths besides .idem/**, .idem.yml and the workflow itself
	Lang       string        // LANG in the jobs' environment
	Jobs       []Job         // in file order; the live `secrets` job is added after them
	Smoke      Smoke         // the image workflow's offline check of the built image
	Dockerfile []byte        // .idem/Dockerfile; its first comment lines are the marker and `# idem-profile: <name>`
	Notes      []string      // printed before the steps to take by hand
}

// Job is one generated job.
type Job struct {
	Name                 string
	Needs, Cache         []string
	Outputs, Artifacts   []string
	Env                  map[string]string
	Network, Live, Heavy bool
	Exclusive, Timeout   string
	Run                  string
	Plain                bool // Run is a constant of the profile and is written as is; any other Run is quoted
}

// Smoke is a step of the image workflow that runs the built image without network, as the job user, on both
// platforms, and fails the workflow when the image is not usable.
type Smoke struct {
	Name   string // the step's name
	Script string // the shell, with $IMAGE and $TAG set; no trailing newline needed
}

// Context is what a profile gets besides the repo.
type Context struct {
	Owner, Repo   string
	DefaultBranch string
	TZ            string
	MinIdem       string // the `idem:` minimum to write
	ActionSha     string // commit of this release's actions
	Version       string // this release, for the comment next to the pin
}

// Profiles are the profiles init knows, in the order it offers them.
var Profiles = []Profile{pnpm{}, generic{}}

// Lookup returns the profile with this name, or nil.
func Lookup(name string) Profile {
	for _, p := range Profiles {
		if p.Name() == name {
			return p
		}
	}
	return nil
}
