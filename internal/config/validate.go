package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
)

var (
	jobName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	digest    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	platform  = regexp.MustCompile(`^linux/(amd64|arm64)$`)
	shmSize   = regexp.MustCompile(`^[0-9]+[kmg]?$`)
	userinfo  = regexp.MustCompile(`(?i)^([a-z][a-z0-9+.-]*:)?(//)?[^/?#@]*@`)
	proxyVars = []string{"http_proxy", "https_proxy", "no_proxy"}
)

// Builtins are the `uses:` values idem knows (design §3).
var Builtins = []string{"idem/secrets"}

func validate(c *Config) error {
	if c.Version != 1 {
		return fmt.Errorf("version: must be 1, got %d", c.Version)
	}
	if c.Idem != "" && !semver.IsValid("v"+c.Idem) {
		return fmt.Errorf("idem: %q is not a semver version like 0.1.0", c.Idem)
	}
	if err := validateImage(c.Image); err != nil {
		return err
	}
	if c.Retention < c.AttestWindow {
		return fmt.Errorf("retention (%s) must be at least attest-window (%s)", c.Retention, c.AttestWindow)
	}
	if err := validateEnv("env", c.Env); err != nil {
		return err
	}
	for _, name := range c.JobOrder {
		if err := validateJob(c, c.Jobs[name]); err != nil {
			return err
		}
	}
	if err := validateTargets(c); err != nil {
		return err
	}
	return checkCycles(c)
}

func validateImage(i Image) error {
	if i.Ref == "" {
		return errors.New("image.ref: required")
	}
	if strings.Contains(i.Ref, "@") || strings.Contains(i.Ref[strings.LastIndex(i.Ref, "/")+1:], ":") {
		return fmt.Errorf("image.ref: %q must be a repository without tag or digest", i.Ref)
	}
	for _, d := range []struct{ field, v string }{{"image.index", i.Index}, {"image.inputs-hash", i.InputsHash}} {
		if d.v != "" && !digest.MatchString(d.v) {
			return fmt.Errorf("%s: %q is not sha256:<64 hex>", d.field, d.v)
		}
	}
	for p, d := range i.Platforms {
		if !platform.MatchString(p) {
			return fmt.Errorf("image.platforms: %q is not linux/amd64 or linux/arm64", p)
		}
		if !digest.MatchString(d) {
			return fmt.Errorf("image.platforms.%s: %q is not sha256:<64 hex>", p, d)
		}
	}
	if (i.Index == "") != (len(i.Platforms) == 0) {
		return errors.New("image: index and platforms are written together by `idem image bump`")
	}
	return nil
}

func validateEnv(field string, env map[string]string) error {
	for k, v := range env {
		if slices.Contains(proxyVars, strings.ToLower(k)) && userinfo.MatchString(v) {
			return fmt.Errorf("%s.%s: proxy URLs with credentials are not passed to jobs", field, k)
		}
	}
	return nil
}

func validateJob(c *Config, j *Job) error {
	at := "jobs." + j.Name
	if !jobName.MatchString(j.Name) {
		return fmt.Errorf("%s: job names use a-z, 0-9 and -", at)
	}
	if len(j.Steps) == 0 {
		return fmt.Errorf("%s: needs steps or uses", at)
	}
	for i, s := range j.Steps {
		sat := fmt.Sprintf("%s.steps[%d]", at, i)
		switch {
		case (s.Run == "") == (s.Uses == ""):
			return fmt.Errorf("%s: set exactly one of run or uses", sat)
		case s.Uses != "" && !slices.Contains(Builtins, s.Uses):
			return fmt.Errorf("%s: unknown built-in %q (known: %s)", sat, s.Uses, strings.Join(Builtins, ", "))
		case s.Run != "" && len(s.With) > 0:
			return fmt.Errorf("%s: with is only allowed next to uses", sat)
		}
		if err := validateEnv(sat+".env", s.Env); err != nil {
			return err
		}
	}
	if err := validateEnv(at+".env", j.Env); err != nil {
		return err
	}
	for _, list := range []struct {
		field string
		paths []string
	}{{"outputs", j.Outputs}, {"artifacts", j.Artifacts}} {
		for _, p := range list.paths {
			if !workspacePath(p) {
				return fmt.Errorf("%s.%s: %q must be a relative path inside the workspace (no .., not absolute)", at, list.field, p)
			}
		}
	}
	for _, p := range j.Cache {
		if !strings.HasPrefix(p, "/") || strings.Contains(p, "..") || strings.ContainsAny(p, ",") {
			return fmt.Errorf("%s.cache: %q must be an absolute container path", at, p)
		}
	}
	if len(j.Cache) > 0 && !j.Network {
		return fmt.Errorf("%s: cache is only allowed on network jobs", at)
	}
	if !shmSize.MatchString(j.Shm) {
		return fmt.Errorf("%s.shm: %q is not a size like 1g or 512m", at, j.Shm)
	}
	if j.Exclusive != "" && !jobName.MatchString(j.Exclusive) {
		return fmt.Errorf("%s.exclusive: lock names use a-z, 0-9 and -", at)
	}
	if j.Hang > 0 && j.Hang < MinHang {
		return fmt.Errorf("%s.hang: %s is shorter than %s; use %s or longer, or off", at, j.Hang, MinHang, MinHang)
	}
	if j.PostDeploy && j.Live {
		return fmt.Errorf("%s: post-deploy and live can't be combined", at)
	}
	seen := map[string]bool{}
	for _, n := range j.Needs {
		dep, ok := c.Jobs[n]
		switch {
		case !ok:
			return fmt.Errorf("%s.needs: unknown job %q", at, n)
		case n == j.Name:
			return fmt.Errorf("%s.needs: a job can't need itself", at)
		case seen[n]:
			return fmt.Errorf("%s.needs: %q listed twice", at, n)
		case dep.PostDeploy && !j.PostDeploy:
			return fmt.Errorf("%s.needs: ordinary job can't need post-deploy job %q (it runs only inside a target)", at, n)
		case dep.Live && !j.Live:
			return fmt.Errorf("%s.needs: non-live job can't need live job %q (its result must not depend on inputs that change without a commit)", at, n)
		}
		seen[n] = true
	}
	return nil
}

// workspacePath: a relative path that stays inside the workspace.
func workspacePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return false
	}
	for _, c := range strings.Split(strings.TrimSuffix(p, "/"), "/") {
		if c == ".." || c == "." || c == "" { // one spelling per path: "./dist" and "dist" would hash differently
			return false
		}
	}
	return true
}

// checkCycles reports the first cycle found, in file order, as "cycle: a → b → a".
func checkCycles(c *Config) error {
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var stack []string
	var visit func(string) error
	visit = func(n string) error {
		color[n] = grey
		stack = append(stack, n)
		for _, d := range c.Jobs[n].Needs {
			switch color[d] {
			case grey:
				i := slices.Index(stack, d)
				return fmt.Errorf("cycle: %s → %s", strings.Join(stack[i:], " → "), d)
			case white:
				if err := visit(d); err != nil {
					return err
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
		return nil
	}
	for _, n := range c.JobOrder {
		if color[n] == white {
			if err := visit(n); err != nil {
				return err
			}
		}
	}
	return nil
}
