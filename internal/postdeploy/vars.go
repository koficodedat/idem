// Package postdeploy runs post-deploy targets (design §4.9).
package postdeploy

import (
	"fmt"
	"regexp"
	"strconv"
)

// Vars holds the values of the placeholders {url}, {sha}, {sha7} and {pr}.
type Vars struct {
	URL, Sha string
	PR       int
}

var placeholder = regexp.MustCompile(`\{[^{}]*\}`)

// Expand replaces {url}, {sha}, {sha7} and {pr} in s. An unknown placeholder, or {pr} with PR == 0, is an error.
func Expand(s string, v Vars) (string, error) {
	var err error
	out := placeholder.ReplaceAllStringFunc(s, func(p string) string {
		switch p {
		case "{url}":
			return v.URL
		case "{sha}":
			return v.Sha
		case "{sha7}":
			return short(v.Sha)
		case "{pr}":
			if v.PR == 0 && err == nil {
				err = fmt.Errorf("%s has no value here: there is no pull request", p)
			}
			return strconv.Itoa(v.PR)
		}
		if err == nil {
			err = fmt.Errorf("unknown placeholder %s (known: {url} {sha} {sha7} {pr})", p)
		}
		return p
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

// ExpandEnv returns a copy of m with every value expanded.
func ExpandEnv(m map[string]string, v Vars) (map[string]string, error) {
	out := make(map[string]string, len(m))
	for k, val := range m {
		e, err := Expand(val, v)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		out[k] = e
	}
	return out, nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
