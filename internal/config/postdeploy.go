package config

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultTargetTimeout bounds a whole post-deploy target when it sets no timeout (design §4.9).
const DefaultTargetTimeout = 8 * time.Minute

// maxTargetName keeps a success description (tree, name, version, seconds) within GitHub's 140 characters.
const maxTargetName = 40

// Target is one post-deploy target (design §4.9).
type Target struct {
	Name, On, URL string            // On: "pull_request" | "push"
	Env           map[string]string // placeholders {url} {sha} {sha7} {pr} are kept as written
	Timeout       time.Duration     // DefaultTargetTimeout when unset
	Hint          string
	LegacyContext string
	Steps         []TargetStep
}

// StepKind says which field of a TargetStep is set.
type StepKind string

// The kinds of target step.
const (
	KindWait  StepKind = "wait"
	KindMatch StepKind = "match"
	KindJobs  StepKind = "jobs"
	KindRun   StepKind = "run"
)

// TargetStep is one step of a target; the field named by Kind is set.
type TargetStep struct {
	Kind  StepKind
	Wait  *Wait
	Match *Match
	Jobs  []string
	Run   string
}

// Wait holds until a condition is true. Exactly one of Workflow, Comment, URL and Run is set. Author goes with
// Comment, and only with it: the logins whose comment counts.
type Wait struct {
	Workflow, Comment, URL, Run string
	Author                      Logins
}

// Logins is one GitHub login or a list of them. In YAML it is a string or a sequence of strings.
type Logins []string

// UnmarshalYAML takes one login or a list. Each must be a YAML string: author: true would otherwise become the
// login "true".
func (l *Logins) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		s, err := loginNode(n)
		if err != nil {
			return err
		}
		*l = Logins{s}
		return nil
	case yaml.SequenceNode:
		out := make(Logins, 0, len(n.Content))
		for _, e := range n.Content {
			if e.Kind != yaml.ScalarNode {
				return errors.New("author: one login or a list of logins")
			}
			s, err := loginNode(e)
			if err != nil {
				return err
			}
			out = append(out, s)
		}
		*l = out
		return nil
	}
	return errors.New("author: one login or a list of logins")
}

// loginNode is a scalar's value if YAML reads it as a string.
func loginNode(n *yaml.Node) (string, error) {
	if n.ShortTag() != "!!str" {
		return "", fmt.Errorf("author: %s is not a string: quote the login, as in author: \"%s\"", n.Value, n.Value)
	}
	return n.Value, nil
}

// login is a GitHub login: a user's or organization's (letters, digits, '-', and '_' for a managed user), or an
// app's, which ends in "[bot]" (in any case, as logins are compared).
var login = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}(?i:\[bot\])?$`)

// Match checks that the hosted site is this commit's. At least one field is set; every one set must match.
type Match struct {
	Entry  *Entry
	Health *Health
	Run    string
}

// Entry compares the first capture group of Pattern over File and over the hosted page.
type Entry struct{ File, Pattern string }

// Health reads a JSON object from Path on the hosted site. Its Field (default "sha") must name this commit, and each
// field of Expect must be there and equal its value: a bool, a number or a string, with its type.
type Health struct {
	Path, Field string
	Expect      map[string]any
}

// DefaultHealthField is the JSON field a Health check reads when none is set.
const DefaultHealthField = "sha"

type rawTarget struct {
	On            string            `yaml:"on"`
	URL           string            `yaml:"url"`
	Env           map[string]string `yaml:"env"`
	Timeout       string            `yaml:"timeout"`
	Hint          string            `yaml:"hint"`
	LegacyContext string            `yaml:"legacy-context"`
	Steps         []yaml.Node       `yaml:"steps"`
}

// decodeTargets fills c.Targets and c.TargetOrder from the post-deploy: block (nil node: no block).
func decodeTargets(node *yaml.Node, c *Config) error {
	c.Targets = map[string]*Target{}
	if node.Kind == 0 {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("post-deploy: line %d: must be a mapping of target names", node.Line)
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		name := node.Content[i].Value
		if _, dup := c.Targets[name]; dup {
			return fmt.Errorf("post-deploy.%s: defined twice", name)
		}
		t, err := decodeTarget(name, node.Content[i+1])
		if err != nil {
			return err
		}
		c.Targets[name] = t
		c.TargetOrder = append(c.TargetOrder, name)
	}
	return nil
}

func decodeTarget(name string, n *yaml.Node) (*Target, error) {
	at := "post-deploy." + name
	var r rawTarget
	if err := decodeStrict(n, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	t := &Target{Name: name, On: r.On, URL: r.URL, Env: r.Env, Hint: r.Hint, LegacyContext: r.LegacyContext}
	var err error
	if t.Timeout, err = durationOr(r.Timeout, DefaultTargetTimeout, at+".timeout"); err != nil {
		return nil, err
	}
	for i := range r.Steps {
		s, err := decodeStep(&r.Steps[i])
		if err != nil {
			return nil, fmt.Errorf("%s.steps[%d]: %w", at, i, err)
		}
		t.Steps = append(t.Steps, s)
	}
	return t, nil
}

// decodeStep decodes a one-key mapping: wait, match, jobs or run.
func decodeStep(n *yaml.Node) (TargetStep, error) {
	if n.Kind != yaml.MappingNode || len(n.Content) != 2 {
		return TargetStep{}, errors.New("a step has exactly one key: wait, match, jobs or run")
	}
	kind, val := StepKind(n.Content[0].Value), n.Content[1]
	s := TargetStep{Kind: kind}
	var err error
	switch kind {
	case KindWait:
		s.Wait = &Wait{}
		err = decodeStrict(val, s.Wait)
	case KindMatch:
		s.Match = &Match{}
		err = decodeStrict(val, s.Match)
		if err == nil && s.Match.Health != nil && s.Match.Health.Field == "" {
			s.Match.Health.Field = DefaultHealthField
		}
	case KindJobs:
		err = decodeStrict(val, &s.Jobs)
	case KindRun:
		err = decodeStrict(val, &s.Run)
	default:
		return TargetStep{}, fmt.Errorf("unknown step %q (known: wait, match, jobs, run)", kind)
	}
	if err != nil {
		return TargetStep{}, fmt.Errorf("%s: %w", kind, err)
	}
	return s, nil
}

var placeholder = regexp.MustCompile(`\{[^{}]*\}`)

// checkPlaceholders rejects unknown placeholders and any in the forbidden list.
func checkPlaceholders(field, v string, allowed []string, on string) error {
	for _, p := range placeholder.FindAllString(v, -1) {
		switch {
		case p == "{pr}" && on == "push":
			return fmt.Errorf("%s: {pr} can't be used with on: push", field)
		case !slices.Contains(allowed, p):
			return fmt.Errorf("%s: unknown placeholder %s (known: %s)", field, p, strings.Join(allowed, " "))
		}
	}
	return nil
}

func validateTargets(c *Config) error {
	// An ordinary run skips post-deploy jobs: with only those it would plan nothing, and pre-push would block.
	if len(c.JobOrder) > 0 && !slices.ContainsFunc(c.JobOrder, func(n string) bool { return !c.Jobs[n].PostDeploy }) {
		return errors.New("jobs: at least one job must not be post-deploy: an ordinary run would have nothing to run")
	}
	named := map[string]bool{}
	// Legacy context, in lower case (two spellings of one name must not pass as two): the target that posts it.
	legacy := map[string]string{}
	for _, name := range c.TargetOrder {
		t := c.Targets[name]
		if err := validateTarget(c, t); err != nil {
			return err
		}
		if l := t.LegacyContext; l != "" {
			key := strings.ToLower(l)
			if other, ok := legacy[key]; ok {
				return fmt.Errorf("post-deploy.%s.legacy-context: %q is also post-deploy.%s's", name, l, other)
			}
			legacy[key] = name
		}
		for _, s := range t.Steps {
			for _, j := range s.Jobs {
				named[j] = true
			}
		}
	}
	for _, name := range c.JobOrder {
		if c.Jobs[name].PostDeploy && !named[name] {
			return fmt.Errorf("jobs.%s: post-deploy job is named by no target", name)
		}
	}
	return nil
}

func validateTarget(c *Config, t *Target) error {
	at := "post-deploy." + t.Name
	if !jobName.MatchString(t.Name) {
		return fmt.Errorf("%s: target names use a-z, 0-9 and -", at)
	}
	if len(t.Name) > maxTargetName { // a-z, 0-9 and -: one byte each
		return fmt.Errorf("%s: target names are at most %d characters, so the status description stays under GitHub's 140", at, maxTargetName)
	}
	if t.On != "pull_request" && t.On != "push" {
		return fmt.Errorf("%s.on: %q is not pull_request or push", at, t.On)
	}
	if err := validateTargetURL(at+".url", t); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(t.Env)) {
		if err := checkPlaceholders(at+".env."+k, t.Env[k], []string{"{url}", "{sha}", "{sha7}", "{pr}"}, t.On); err != nil {
			return err
		}
	}
	if err := validateEnv(at+".env", t.Env); err != nil {
		return err
	}
	if t.LegacyContext != "" {
		if err := CheckLegacyContext(t.LegacyContext); err != nil {
			return fmt.Errorf("%s.legacy-context: %w", at, err)
		}
	}
	return validateTargetSteps(c, t, at)
}

// checkHTTPS requires an https URL with a host and no credentials. A placeholder may stand in for the host.
func checkHTTPS(field, u string) error {
	rest, ok := strings.CutPrefix(u, "https://")
	if !ok {
		return fmt.Errorf("%s: %q must start with https://", field, u)
	}
	host := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		host = rest[:i]
	}
	switch {
	case host == "":
		return fmt.Errorf("%s: %q has no host", field, u)
	case strings.Contains(host, "@"):
		return fmt.Errorf("%s: %q must not contain credentials", field, u)
	}
	return nil
}

func validateTargetURL(field string, t *Target) error {
	if err := checkHTTPS(field, t.URL); err != nil {
		return err
	}
	return checkPlaceholders(field, t.URL, []string{"{sha}", "{sha7}", "{pr}"}, t.On)
}

func validateTargetSteps(c *Config, t *Target, at string) error {
	if len(t.Steps) == 0 {
		return fmt.Errorf("%s.steps: at least one step is required", at)
	}
	hasMatch := false
	for i, s := range t.Steps {
		sat := fmt.Sprintf("%s.steps[%d]", at, i)
		var err error
		switch s.Kind {
		case KindWait:
			err = validateWait(sat+".wait", s.Wait, t.On)
		case KindMatch:
			hasMatch = true
			err = validateMatch(sat+".match", s.Match)
		case KindJobs:
			err = validateStepJobs(c, sat+".jobs", s.Jobs)
		case KindRun:
			if s.Run == "" {
				err = fmt.Errorf("%s.run: empty command", sat)
			}
		}
		if err != nil {
			return err
		}
	}
	if !hasMatch {
		return fmt.Errorf("%s.steps: needs a match step, so a success always checks the hosted site is this commit's", at)
	}
	return nil
}

func validateWait(at string, w *Wait, on string) error {
	set := 0
	for _, v := range []string{w.Workflow, w.Comment, w.URL, w.Run} {
		if v != "" {
			set++
		}
	}
	if set != 1 {
		return fmt.Errorf("%s: set exactly one of workflow, comment, url or run", at)
	}
	if w.URL != "" {
		if err := checkHTTPS(at+".url", w.URL); err != nil {
			return err
		}
	}
	if w.Comment != "" && on != "pull_request" {
		return fmt.Errorf("%s.comment: only allowed with on: pull_request", at)
	}
	return validateAuthor(at+".author", w)
}

// validateAuthor requires an author on a comment wait: anyone who can comment on the pull request could post the
// text, and a comment releases the wait.
func validateAuthor(at string, w *Wait) error {
	switch {
	case w.Comment == "" && len(w.Author) > 0:
		return fmt.Errorf("%s: only goes with comment", at)
	case w.Comment != "" && len(w.Author) == 0:
		return fmt.Errorf("%s: required with comment: name the login that posts it, as in author: \"github-actions[bot]\" "+
			"for a workflow's GITHUB_TOKEN, since anyone who can comment on the pull request can post the text", at)
	}
	for _, a := range w.Author {
		if !login.MatchString(a) {
			return fmt.Errorf("%s: %q is not a GitHub login (letters, digits, '-' and '_', and [bot] at the end for an app)", at, a)
		}
	}
	return nil
}

func validateMatch(at string, m *Match) error {
	if m.Entry == nil && m.Health == nil && m.Run == "" {
		return fmt.Errorf("%s: set at least one of entry, health or run", at)
	}
	if m.Entry != nil {
		if m.Entry.File == "" || !workspacePath(m.Entry.File) {
			return fmt.Errorf("%s.entry.file: %q must be a relative path inside the workspace", at, m.Entry.File)
		}
		re, err := regexp.Compile(m.Entry.Pattern)
		switch {
		case err != nil:
			return fmt.Errorf("%s.entry.pattern: %w", at, err)
		case re.NumSubexp() < 1:
			return fmt.Errorf("%s.entry.pattern: needs a capture group", at)
		}
	}
	if m.Health != nil {
		if !strings.HasPrefix(m.Health.Path, "/") {
			return fmt.Errorf("%s.health.path: %q must start with /", at, m.Health.Path)
		}
		return validateExpect(at+".health.expect", m.Health.Expect)
	}
	return nil
}

// maxExactFloat is 2^53: from there a float64 no longer holds every whole number, so the value YAML read may not be
// the one written.
const maxExactFloat = 1 << 53

// checkExpectFloat refuses a float that cannot compare safely with a JSON number.
func checkExpectFloat(v float64) error {
	switch {
	case math.IsInf(v, 0) || math.IsNaN(v):
		return errors.New("not a finite number: a JSON number is always finite; quote it if the site sends a string")
	case math.Abs(v) >= maxExactFloat && v == math.Trunc(v):
		return errors.New("a whole number this large loses digits as a float: write it as an integer, or quote it if the site sends a string")
	}
	return nil
}

// validateExpect allows top-level fields with scalar values only: a value is compared, never searched.
func validateExpect(at string, expect map[string]any) error {
	if expect == nil {
		return nil
	}
	if len(expect) == 0 {
		return fmt.Errorf("%s: name at least one field, as in expect: { ok: true }, or leave expect out", at)
	}
	for _, k := range slices.Sorted(maps.Keys(expect)) {
		if k == "" {
			return fmt.Errorf("%s: a field name is empty", at)
		}
		switch v := expect[k].(type) {
		case bool, string, int:
		case float64:
			if err := checkExpectFloat(v); err != nil {
				return fmt.Errorf("%s.%s: %w", at, k, err)
			}
		default:
			return fmt.Errorf("%s.%s: want true, false, a number or a string", at, k)
		}
	}
	return nil
}

func validateStepJobs(c *Config, at string, jobs []string) error {
	if len(jobs) == 0 {
		return fmt.Errorf("%s: name at least one job", at)
	}
	for _, j := range jobs {
		if _, ok := c.Jobs[j]; !ok {
			return fmt.Errorf("%s: unknown job %q", at, j)
		}
	}
	return nil
}

// maxLegacyContext bounds a legacy-context name.
const maxLegacyContext = 100

var legacyContext = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// CheckLegacyContext refuses a legacy-context name that is not a plain status context, or that is idem's own: a
// PR's config must never post over the idem attestation or another target's idem/<name> context.
func CheckLegacyContext(name string) error {
	switch lower := strings.ToLower(name); {
	case lower == "idem" || strings.HasPrefix(lower, "idem/"):
		return fmt.Errorf("%q is idem's own context: name the old context the repo's ruleset used", name)
	case len(name) > maxLegacyContext:
		return fmt.Errorf("%q is longer than %d characters", name, maxLegacyContext)
	case !legacyContext.MatchString(name):
		return fmt.Errorf("%q may use only A-Z, a-z, 0-9, '.', '_', '/' and '-'", name)
	}
	return nil
}
