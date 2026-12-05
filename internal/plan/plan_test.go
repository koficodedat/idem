package plan

import (
	"reflect"
	"testing"

	"github.com/koficodedat/idem/internal/config"
)

func example(t *testing.T) *config.Config {
	t.Helper()
	c, err := config.Load("../config/testdata/example.yml")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func parse(t *testing.T, jobs string) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r}\njobs:\n" + jobs))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func phases(t *testing.T, c *config.Config, mode Mode, only ...string) [][]string {
	t.Helper()
	p, err := Build(c, mode, only)
	if err != nil {
		t.Fatal(err)
	}
	return p.Phases
}

func TestExampleFull(t *testing.T) {
	want := [][]string{{"install"}, {"check"}, {"typecheck"}, {"unit"}, {"build"}, {"e2e"}, {"audit"}, {"secrets"}}
	if got := phases(t, example(t), Full); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

func TestExampleReuseRunsLiveJobsAndTheirNeeds(t *testing.T) {
	want := [][]string{{"install"}, {"audit"}, {"secrets"}}
	if got := phases(t, example(t), Reuse); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

func TestOnlyIsPartialWithNeeds(t *testing.T) {
	p, err := Build(example(t), Full, []string{"unit"})
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"install"}, {"check"}, {"typecheck"}, {"unit"}}
	if !reflect.DeepEqual(p.Phases, want) || !p.Partial {
		t.Errorf("got %v partial=%v", p.Phases, p.Partial)
	}
	if _, err := Build(example(t), Full, []string{"nope"}); err == nil {
		t.Error("unknown job accepted")
	}
}

func TestParallelWaves(t *testing.T) {
	c := parse(t, `
  install: {steps: [{run: i}]}
  lint: {needs: [install], steps: [{run: l}]}
  types: {needs: [install], steps: [{run: t}]}
  unit: {needs: [install], steps: [{run: u}]}
  build: {needs: [lint, types], steps: [{run: b}]}
  scan: {live: true, needs: [build], steps: [{run: s}]}
  audit: {live: true, steps: [{run: a}]}
`)
	want := [][]string{{"install"}, {"lint", "types", "unit"}, {"build"}, {"scan"}, {"audit"}}
	if got := phases(t, c, Full); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

func TestLiveNeedingLiveRunsAfterIt(t *testing.T) {
	c := parse(t, `
  report: {live: true, needs: [fetch], steps: [{run: r}]}
  fetch: {live: true, steps: [{run: f}]}
`)
	want := [][]string{{"fetch"}, {"report"}}
	if got := phases(t, c, Full); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestSkipped(t *testing.T) {
	p, _ := Build(example(t), Full, nil)
	if got, want := p.Skipped("check"), []string{"typecheck", "unit", "build", "e2e"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Skipped(check) = %v, want %v", got, want)
	}
	if got, want := p.Skipped("install"), []string{"check", "typecheck", "unit", "build", "e2e", "audit"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Skipped(install) = %v, want %v", got, want)
	}
	if got := p.Skipped("secrets"); len(got) != 0 {
		t.Errorf("Skipped(secrets) = %v", got)
	}
}

const postDeployJobs = `  install: {steps: [{run: x}]}
  build: {needs: [install], steps: [{run: x}]}
  e2e-hosted: {needs: [build], post-deploy: true, network: true, steps: [{run: x}]}
`

func postDeployConfig(t *testing.T) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte("version: 1\nimage: {ref: ghcr.io/o/r}\njobs:\n" + postDeployJobs +
		"post-deploy:\n  preview:\n    on: push\n    url: https://example.dev\n    steps:\n" +
		"      - match: { entry: { file: dist/index.html, pattern: 'a(b)' } }\n      - jobs: [e2e-hosted]\n"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestFullRunLeavesPostDeployJobsOut(t *testing.T) {
	p, err := Build(postDeployConfig(t), Full, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.Jobs(), []string{"install", "build"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestNamedPostDeployJobPlansItsNeeds(t *testing.T) {
	p, err := Build(postDeployConfig(t), Full, []string{"e2e-hosted"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.Jobs(), []string{"install", "build", "e2e-hosted"}; !reflect.DeepEqual(got, want) || !p.Partial {
		t.Errorf("got %v partial=%v want %v", got, p.Partial, want)
	}
}
