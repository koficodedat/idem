package initcmd

import (
	"fmt"
	"io/fs"
	"strings"
)

// Candidate is a profile whose root marker is in the repo.
type Candidate struct {
	Profile  Profile
	Evidence []string
}

// Choose picks the profile init writes, and says why in a few words.
//
// With a name (--profile) it skips detection but still asks that profile whether it fits, so `--profile pnpm`
// without a pnpm-lock.yaml is an error; generic always fits. Without a name it looks at the repo root: one match
// is used, none means generic, and several are put to ask, which is nil when there is no terminal to ask on.
// Never guess among several: a wrong guess writes a gate that passes while testing half the repo.
func Choose(profiles []Profile, root fs.FS, name string, ask func([]Candidate) (Profile, error)) (Profile, string, error) {
	if name != "" {
		for _, p := range profiles {
			if p.Name() != name {
				continue
			}
			m, err := p.Detect(root)
			if err != nil {
				return nil, "", err
			}
			if !m.Found {
				return nil, "", fmt.Errorf("--profile %s: no %s at the repository root", name, strings.Join(m.Markers, " or "))
			}
			return p, "--profile", nil
		}
		return nil, "", fmt.Errorf("unknown profile %q: init knows %s", name, names(profiles))
	}
	var found []Candidate
	var fallback Profile
	for _, p := range profiles {
		if p.Name() == genericName {
			fallback = p
			continue
		}
		m, err := p.Detect(root)
		if err != nil {
			return nil, "", err
		}
		if m.Found {
			found = append(found, Candidate{p, m.Evidence})
		}
	}
	switch {
	case len(found) == 1:
		return found[0].Profile, "found " + strings.Join(found[0].Evidence, ", "), nil
	case len(found) == 0 && fallback != nil:
		return fallback, "no known language at the repository root: writing a skeleton", nil
	case len(found) == 0:
		return nil, "", fmt.Errorf("no known language at the repository root, and init has no generic profile")
	}
	var evidence, options []string
	for _, c := range found {
		evidence = append(evidence, c.Evidence...)
		options = append(options, "`idem init --profile "+c.Profile.Name()+"`")
	}
	if ask == nil {
		return nil, "", fmt.Errorf("found %s: run %s", strings.Join(evidence, " and "), strings.Join(options, " or "))
	}
	p, err := ask(found)
	if err != nil {
		return nil, "", err
	}
	return p, "chosen from " + strings.Join(evidence, " and "), nil
}

func names(profiles []Profile) string {
	var n []string
	for _, p := range profiles {
		n = append(n, p.Name())
	}
	return strings.Join(n, ", ")
}

// ProfileNames lists the profiles init knows, for help text.
func ProfileNames() string { return names(Profiles) }
