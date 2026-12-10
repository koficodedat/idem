package initcmd

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

var (
	initMarkerRe  = regexp.MustCompile(`(?m)^# The gate image for idem`)
	profileLineRe = regexp.MustCompile(`(?m)^# idem-profile: (\S+)[ \t]*$`)
)

// LacksProfileLine reports whether a Dockerfile is one init wrote before profiles existed: it has the init marker
// and no `# idem-profile:` line. Writing a new one in its place changes the image inputs hash.
func LacksProfileLine(dockerfile []byte) bool {
	return initMarkerRe.Match(dockerfile) && !profileLineRe.Match(dockerfile)
}

// CheckDockerfile verifies that an init-written .idem/Dockerfile still matches what the repo declares, using the
// check of the profile the Dockerfile names (`# idem-profile: <name>`). A Dockerfile with the init marker and no
// profile line was written before profiles existed: it is a pnpm one. A Dockerfile init didn't write is left to
// its owner.
func CheckDockerfile(root fs.FS) error {
	df, err := fs.ReadFile(root, ".idem/Dockerfile")
	if err != nil {
		return err
	}
	if !initMarkerRe.Match(df) {
		return nil
	}
	name := "pnpm"
	if m := profileLineRe.FindSubmatch(df); m != nil {
		name = string(m[1])
	}
	p := Lookup(name)
	if p == nil {
		return fmt.Errorf(".idem/Dockerfile names the profile %q, which this idem doesn't know: it was written by a newer idem init. Upgrade idem", name)
	}
	problems, err := p.CheckDockerfile(root, df)
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf(".idem/Dockerfile doesn't match the repo: %s. Update it (idem init --force rewrites it), then push", strings.Join(problems, "; "))
	}
	return nil
}
