package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const pdJobs = "jobs:\n  build: {steps: [{run: x}]}\n  e2e-hosted: {post-deploy: true, network: true, steps: [{run: x}]}\n"

const pdExample = head + pdJobs + `post-deploy:
  preview:
    on: pull_request
    url: https://pr-{pr}.example.dev
    env:
      E2E_BASE_URL: "{url}"
    hint: See the runbook
    steps:
      - wait: { workflow: ci.yml }
      - wait: { comment: "Preview (commit {sha7})", author: "github-actions[bot]" }
      - jobs: [build]
      - match: { entry: { file: dist/index.html, pattern: '/assets/(index-[\w-]+\.js)' }, health: { path: /api/health } }
      - jobs: [e2e-hosted]
  production:
    on: push
    url: https://example.dev
    timeout: 12m
    env: { E2E_BASE_URL: "{url}" }
    steps:
      - wait: { workflow: deploy.yml }
      - run: echo hi
      - match: { entry: { file: dist/index.html, pattern: '/assets/(index-[\w-]+\.js)' } }
      - jobs: [e2e-hosted]
`

func TestPostDeployExampleParses(t *testing.T) {
	c, err := Parse([]byte(pdExample))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.TargetOrder, []string{"preview", "production"}) {
		t.Errorf("TargetOrder = %v", c.TargetOrder)
	}
	if !c.Jobs["e2e-hosted"].PostDeploy || c.Jobs["build"].PostDeploy {
		t.Error("PostDeploy flags wrong")
	}
	pattern := `/assets/(index-[\w-]+\.js)`
	want := &Target{
		Name: "preview", On: "pull_request", URL: "https://pr-{pr}.example.dev",
		Env:     map[string]string{"E2E_BASE_URL": "{url}"},
		Timeout: DefaultTargetTimeout, Hint: "See the runbook",
		Steps: []TargetStep{
			{Kind: KindWait, Wait: &Wait{Workflow: "ci.yml"}},
			{Kind: KindWait, Wait: &Wait{Comment: "Preview (commit {sha7})", Author: Logins{"github-actions[bot]"}}},
			{Kind: KindJobs, Jobs: []string{"build"}},
			{Kind: KindMatch, Match: &Match{
				Entry:  &Entry{File: "dist/index.html", Pattern: pattern},
				Health: &Health{Path: "/api/health", Field: "sha"},
			}},
			{Kind: KindJobs, Jobs: []string{"e2e-hosted"}},
		},
	}
	if got := c.Targets["preview"]; !reflect.DeepEqual(got, want) {
		t.Errorf("preview = %+v\nwant %+v", got, want)
	}
	prod := c.Targets["production"]
	if prod.Timeout != 12*time.Minute || prod.On != "push" || len(prod.Steps) != 4 {
		t.Errorf("production = %+v", prod)
	}
	if prod.Steps[1].Kind != KindRun || prod.Steps[1].Run != "echo hi" {
		t.Errorf("production step 1 = %+v", prod.Steps[1])
	}
	if prod.Steps[2].Match.Health != nil {
		t.Errorf("production health = %+v, want nil", prod.Steps[2].Match.Health)
	}
}

func TestNoPostDeployBlock(t *testing.T) {
	c, err := Parse([]byte(head + "jobs: {a: {steps: [{run: x}]}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Targets) != 0 || len(c.TargetOrder) != 0 {
		t.Errorf("targets = %v %v", c.Targets, c.TargetOrder)
	}
}

// pdTarget builds a config whose single target "alpha" has the given body lines (indented under alpha).
func pdTarget(jobs, body string) string {
	return head + jobs + "post-deploy:\n  alpha:\n" + body
}

const goodMatch = "      - match: { run: ok }\n"

func TestPostDeployErrors(t *testing.T) {
	ok := "    on: pull_request\n    url: https://example.dev\n    steps:\n" + goodMatch
	okPush := "    on: push\n    url: https://example.dev\n    steps:\n" + goodMatch
	for _, tc := range []struct{ name, yaml, want string }{
		{"unknown key", pdTarget(pdJobs, ok+"    nope: 1\n"), "post-deploy.alpha: "},
		{"unknown key text", pdTarget(pdJobs, ok+"    nope: 1\n"), "field nope not found"},
		{"bad on", pdTarget(pdJobs, "    on: tag\n    url: https://e.dev\n    steps:\n"+goodMatch), "post-deploy.alpha.on:"},
		{"pr in url on push", pdTarget(pdJobs, "    on: push\n    url: https://pr-{pr}.example.dev\n    steps:\n"+goodMatch), "post-deploy.alpha.url: {pr}"},
		{"pr in env on push", pdTarget(pdJobs, okPush+"    env: {A: \"{pr}\"}\n"), "post-deploy.alpha.env.A: {pr}"},
		{"unknown placeholder", pdTarget(pdJobs, ok+"    env: {A: \"{branch}\"}\n"), "post-deploy.alpha.env.A: unknown placeholder {branch}"},
		{"url placeholder in url", pdTarget(pdJobs, "    on: push\n    url: https://{url}\n    steps:\n"+goodMatch), "post-deploy.alpha.url: unknown placeholder {url}"},
		{"http url", pdTarget(pdJobs, "    on: push\n    url: http://example.dev\n    steps:\n"+goodMatch), "post-deploy.alpha.url: "},
		{"no match step", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - run: x\n"), "post-deploy.alpha.steps: needs a match step"},
		{"no steps", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n"), "post-deploy.alpha.steps: "},
		{"wait two kinds", pdTarget(pdJobs, ok+"      - wait: {workflow: a.yml, run: x}\n"), "post-deploy.alpha.steps[1].wait: set exactly one"},
		{"wait none", pdTarget(pdJobs, ok+"      - wait: {}\n"), "post-deploy.alpha.steps[1].wait: set exactly one"},
		{"comment on push", pdTarget(pdJobs, okPush+"      - wait: {comment: hi, author: \"alpha-bot[bot]\"}\n"), "post-deploy.alpha.steps[1].wait.comment: "},
		// Anyone who can comment on the pull request could post the text: the step must say whose comment counts.
		{"comment without author", pdTarget(pdJobs, ok+"      - wait: {comment: hi}\n"), "post-deploy.alpha.steps[1].wait.author: required with comment"},
		{"comment without author says what to add", pdTarget(pdJobs, ok+"      - wait: {comment: hi}\n"), `author: "github-actions[bot]"`},
		{"comment with null author", pdTarget(pdJobs, ok+"      - wait: {comment: hi, author: null}\n"), "post-deploy.alpha.steps[1].wait.author: required with comment"},
		{"comment with no authors", pdTarget(pdJobs, ok+"      - wait: {comment: hi, author: []}\n"), "post-deploy.alpha.steps[1].wait.author: required with comment"},
		{"author without comment", pdTarget(pdJobs, ok+"      - wait: {workflow: ci.yml, author: alpha}\n"), "post-deploy.alpha.steps[1].wait.author: only goes with comment"},
		{"author not a login", pdTarget(pdJobs, ok+"      - wait: {comment: hi, author: \"alpha beta\"}\n"), `post-deploy.alpha.steps[1].wait.author: "alpha beta" is not a GitHub login`},
		{"author empty login", pdTarget(pdJobs, ok+"      - wait: {comment: hi, author: [alpha, \"\"]}\n"), `post-deploy.alpha.steps[1].wait.author: "" is not a GitHub login`},
		{"author placeholder", pdTarget(pdJobs, ok+"      - wait: {comment: hi, author: \"{pr}\"}\n"), `post-deploy.alpha.steps[1].wait.author: "{pr}" is not a GitHub login`},
		{"expect empty", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: {}}}\n"), "post-deploy.alpha.steps[0].match.health.expect: name at least one field"},
		{"expect a list", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: [ok]}}\n"), "post-deploy.alpha.steps[0]: match: "},
		{"expect a nested value", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: {ok: {a: 1}}}}\n"), `post-deploy.alpha.steps[0].match.health.expect.ok: want true, false, a number or a string`},
		{"expect a list value", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: {ok: [1]}}}\n"), `post-deploy.alpha.steps[0].match.health.expect.ok: want true, false, a number or a string`},
		{"expect null", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: {ok: null}}}\n"), `post-deploy.alpha.steps[0].match.health.expect.ok: want true, false, a number or a string`},
		{"expect empty key", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: {\"\": true}}}\n"), `post-deploy.alpha.steps[0].match.health.expect: a field name is empty`},
		// A value that can never compare safely with a JSON number is refused with what to write instead.
		{"expect inf", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: {v: .inf}}}\n"), `post-deploy.alpha.steps[0].match.health.expect.v: not a finite number`},
		{"expect nan", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: {v: .nan}}}\n"), `post-deploy.alpha.steps[0].match.health.expect.v: not a finite number`},
		{"expect huge float", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: {v: 9007199254740993.0}}}\n"), `post-deploy.alpha.steps[0].match.health.expect.v: a whole number this large`},
		{"expect huge float says what to write", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /h, expect: {v: 1e300}}}\n"), `write it as an integer, or quote it if the site sends a string`},
		// author: true would otherwise become the login "true": a login is a string.
		{"author a bool", pdTarget(pdJobs, ok+"      - wait: {comment: hi, author: true}\n"), `post-deploy.alpha.steps[1]: wait: author: true is not a string: quote the login`},
		{"author a number", pdTarget(pdJobs, ok+"      - wait: {comment: hi, author: 123}\n"), `author: 123 is not a string: quote the login`},
		{"author list with a bool", pdTarget(pdJobs, ok+"      - wait: {comment: hi, author: [alpha, yes, false]}\n"), `author: false is not a string: quote the login`},
		{"author mapping", pdTarget(pdJobs, ok+"      - wait: {comment: hi, author: {login: alpha}}\n"), "post-deploy.alpha.steps[1]: wait: author: one login or a list of logins"},
		{"match none", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {}\n"), "post-deploy.alpha.steps[0].match: "},
		{"bad pattern", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {entry: {file: a, pattern: '('}}\n"), "post-deploy.alpha.steps[0].match.entry.pattern: "},
		{"no capture group", pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {entry: {file: a, pattern: 'abc'}}\n"), "capture group"},
		{"unknown job", pdTarget(pdJobs, ok+"      - jobs: [zz]\n"), `post-deploy.alpha.steps[1].jobs: unknown job "zz"`},
		{"unnamed post-deploy job", head + pdJobs + "post-deploy: {}\n", `jobs.e2e-hosted: post-deploy job is named by no target`},
		{"ordinary needs post-deploy", head + "jobs:\n  e2e-hosted: {post-deploy: true, steps: [{run: x}]}\n  a: {needs: [e2e-hosted], steps: [{run: x}]}\npost-deploy:\n  alpha:\n    on: push\n    url: https://example.dev\n    steps:\n      - jobs: [e2e-hosted]\n" + goodMatch, "jobs.a.needs: ordinary job can't need post-deploy job"},
		{"post-deploy and live", head + "jobs:\n  a: {post-deploy: true, live: true, steps: [{run: x}]}\npost-deploy:\n  alpha:\n    on: push\n    url: https://example.dev\n    steps:\n      - jobs: [a]\n" + goodMatch, "jobs.a: post-deploy and live can't be combined"},
		{"http wait url", pdTarget(pdJobs, ok+"      - wait: {url: \"http://example.dev/up\"}\n"), "post-deploy.alpha.steps[1].wait.url: "},
		{"wait url userinfo", pdTarget(pdJobs, ok+"      - wait: {url: \"https://u:pw@example.dev\"}\n"), "post-deploy.alpha.steps[1].wait.url: "},
		{"wait url empty host", pdTarget(pdJobs, ok+"      - wait: {url: \"https:///x\"}\n"), "post-deploy.alpha.steps[1].wait.url: "},
		{"url userinfo", pdTarget(pdJobs, "    on: push\n    url: https://u:pw@example.dev\n    steps:\n"+goodMatch), "post-deploy.alpha.url: "},
		{"url empty host", pdTarget(pdJobs, "    on: push\n    url: https://\n    steps:\n"+goodMatch), "post-deploy.alpha.url: "},
		{"url empty host with path", pdTarget(pdJobs, "    on: push\n    url: https:///x\n    steps:\n"+goodMatch), "post-deploy.alpha.url: "},
		{"every job post-deploy", head + "jobs:\n  e2e-hosted: {post-deploy: true, steps: [{run: x}]}\npost-deploy:\n  alpha:\n    on: push\n    url: https://example.dev\n    steps:\n      - jobs: [e2e-hosted]\n" + goodMatch, "at least one job must not be post-deploy"},
		{"long target name", head + pdJobs + "post-deploy:\n  " + strings.Repeat("a", 41) + ":\n" + ok + "      - jobs: [e2e-hosted]\n", "target names are at most 40 characters"},
		{"bad name", head + pdJobs + "post-deploy:\n  Alpha_1:\n" + ok, "post-deploy.Alpha_1: "},
		{"bad timeout", pdTarget(pdJobs, ok+"    timeout: soon\n"), "post-deploy.alpha.timeout: "},
		{"step two keys", pdTarget(pdJobs, ok+"      - {run: x, jobs: [build]}\n"), "post-deploy.alpha.steps[1]: "},
		{"step no keys", pdTarget(pdJobs, ok+"      - {}\n"), "post-deploy.alpha.steps[1]: "},
		// A legacy context must never be idem's own: a PR's config could post over the attestation.
		{"legacy idem", pdTarget(pdJobs, ok+"    legacy-context: idem\n"), "post-deploy.alpha.legacy-context: "},
		{"legacy idem any case", pdTarget(pdJobs, ok+"    legacy-context: IDEM\n"), "post-deploy.alpha.legacy-context: "},
		{"legacy idem target", pdTarget(pdJobs, ok+"    legacy-context: idem/beta\n"), "post-deploy.alpha.legacy-context: "},
		{"legacy own context", pdTarget(pdJobs, ok+"    legacy-context: idem/alpha\n"), "post-deploy.alpha.legacy-context: "},
		{"legacy space", pdTarget(pdJobs, ok+"    legacy-context: \"old e2e\"\n"), "post-deploy.alpha.legacy-context: "},
		{"legacy colon", pdTarget(pdJobs, ok+"    legacy-context: \"old:e2e\"\n"), "post-deploy.alpha.legacy-context: "},
		{"legacy too long", pdTarget(pdJobs, ok+"    legacy-context: "+strings.Repeat("a", 101)+"\n"), "post-deploy.alpha.legacy-context: "},
		{"legacy shared", head + pdJobs + "post-deploy:\n  alpha:\n" + ok + "    legacy-context: old-e2e\n  beta:\n" + ok + "    legacy-context: old-e2e\n",
			`post-deploy.beta.legacy-context: "old-e2e" is also post-deploy.alpha's`},
		{"legacy shared in another case", head + pdJobs + "post-deploy:\n  alpha:\n" + ok + "    legacy-context: Old-E2E\n  beta:\n" + ok + "    legacy-context: old-e2e\n",
			`post-deploy.beta.legacy-context: "old-e2e" is also post-deploy.alpha's`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestPostDeployTargetNameAtTheCap(t *testing.T) {
	ok := "    on: push\n    url: https://example.dev\n    steps:\n" + goodMatch
	if _, err := Parse([]byte(head + pdJobs + "post-deploy:\n  " + strings.Repeat("a", 40) + ":\n" + ok + "      - jobs: [e2e-hosted]\n")); err != nil {
		t.Errorf("a 40-character name: %v", err)
	}
}

func TestPostDeployWaitURLValid(t *testing.T) {
	y := pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - wait: {url: \"https://{sha7}.example.dev/up\"}\n"+goodMatch+"      - jobs: [e2e-hosted]\n")
	if _, err := Parse([]byte(y)); err != nil {
		t.Fatal(err)
	}
}

// expect keeps each value's YAML type: true is a bool, "true" a string, 2 a number.
func TestPostDeployHealthExpect(t *testing.T) {
	y := pdTarget(pdJobs, "    on: push\n    url: https://example.dev\n    steps:\n      - match: {health: {path: /api/health, field: build, expect: {ok: true, status: \"true\", v: 2, w: 1.5}}}\n      - jobs: [e2e-hosted]\n")
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	want := &Health{Path: "/api/health", Field: "build", Expect: map[string]any{"ok": true, "status": "true", "v": 2, "w": 1.5}}
	if got := c.Targets["alpha"].Steps[0].Match.Health; !reflect.DeepEqual(got, want) {
		t.Errorf("health = %#v, want %#v", got, want)
	}
}

// author is one login or a list; an app keeps its [bot] suffix.
func TestPostDeployCommentAuthorForms(t *testing.T) {
	for _, tc := range []struct {
		author string
		want   Logins
	}{
		{`"github-actions[bot]"`, Logins{"github-actions[bot]"}},
		{"Alpha-Bot", Logins{"Alpha-Bot"}},
		{`"Deploy-Bot[BOT]"`, Logins{"Deploy-Bot[BOT]"}}, // compared without regard to case, suffix too
		{`"123"`, Logins{"123"}},
		{`[alpha, "true", yes]`, Logins{"alpha", "true", "yes"}}, // yes is a string in YAML 1.2
		{`[alpha, "beta-ci[bot]", gamma_corp]`, Logins{"alpha", "beta-ci[bot]", "gamma_corp"}},
	} {
		y := pdTarget(pdJobs, "    on: pull_request\n    url: https://example.dev\n    steps:\n      - wait: {comment: hi, author: "+tc.author+"}\n"+goodMatch+"      - jobs: [e2e-hosted]\n")
		c, err := Parse([]byte(y))
		if err != nil {
			t.Errorf("author %s: %v", tc.author, err)
			continue
		}
		if got := c.Targets["alpha"].Steps[0].Wait.Author; !slices.Equal(got, tc.want) {
			t.Errorf("author %s = %q, want %q", tc.author, got, tc.want)
		}
	}
	// In block style a [bot] login needs no quotes; in a flow mapping ({...}) YAML needs them.
	y := pdTarget(pdJobs, "    on: pull_request\n    url: https://example.dev\n    steps:\n      - wait:\n          comment: hi\n          author: github-actions[bot]\n"+goodMatch+"      - jobs: [e2e-hosted]\n")
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Targets["alpha"].Steps[0].Wait.Author; !slices.Equal(got, Logins{"github-actions[bot]"}) {
		t.Errorf("block author = %q", got)
	}
}

func TestPostDeployPlaceholdersAllowed(t *testing.T) {
	y := pdTarget(pdJobs, "    on: pull_request\n    url: https://{sha7}.example.dev\n    env: {A: \"{url}/{sha}/{sha7}/{pr}\"}\n    steps:\n"+goodMatch+"      - jobs: [e2e-hosted]\n")
	if _, err := Parse([]byte(y)); err != nil {
		t.Fatal(err)
	}
}

func TestPostDeployLegacyContextAllowed(t *testing.T) {
	body := "    on: push\n    url: https://example.dev\n    steps:\n" + goodMatch + "      - jobs: [e2e-hosted]\n"
	for _, name := range []string{"e2e-preview", "ci/e2e.preview_1", "Preview-E2E", strings.Repeat("a", 100), "idemx", "x/idem/y"} {
		if _, err := Parse([]byte(pdTarget(pdJobs, body+"    legacy-context: \""+name+"\"\n"))); err != nil {
			t.Errorf("legacy-context %q: %v", name, err)
		}
		if err := CheckLegacyContext(name); err != nil {
			t.Errorf("CheckLegacyContext(%q) = %v", name, err)
		}
	}
	for _, name := range []string{"", "idem", "Idem", "idem/alpha", "IDEM/x", "a b", "a\nb", "a:b", strings.Repeat("a", 101)} {
		if CheckLegacyContext(name) == nil {
			t.Errorf("CheckLegacyContext(%q) accepted it", name)
		}
	}
}
