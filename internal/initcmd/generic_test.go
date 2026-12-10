package initcmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/plan"
)

func genericFiles(t *testing.T, repo string) map[string][]byte {
	t.Helper()
	t.Setenv("TZ", "UTC")
	ctx, err := NewContext("alpha", "beta", "main", "0.4.0", goldenSha, "0.4.0")
	if err != nil {
		t.Fatal(err)
	}
	files, plan, err := Generate(generic{}, os.DirFS(repo), ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Notes) == 0 {
		t.Error("the generic profile says nothing about editing the skeleton")
	}
	return files
}

func TestGenericGolden(t *testing.T) {
	files := genericFiles(t, t.TempDir())
	if len(files) != 3 {
		t.Errorf("init writes %d files, want 3", len(files))
	}
	for _, p := range []string{config.FileName, ".idem/Dockerfile"} {
		checkGolden(t, filepath.Join("testdata", "golden", "generic", p), files[p])
	}
	wf := string(files[".github/workflows/idem-image.yml"])
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(wf), &doc); err != nil {
		t.Fatalf("workflow is not YAML: %v", err)
	}
	if strings.Contains(wf, "pnpm") || strings.Contains(wf, "package.json") || strings.Contains(wf, ".nvmrc") {
		t.Errorf("the generic workflow mentions pnpm files:\n%s", wf)
	}
	if got := strings.Count(wf, "paths: [.idem/**, .idem.yml, .github/workflows/idem-image.yml]"); got != 2 {
		t.Errorf("workflow paths lines = %d, want 2 (push and pull_request)", got)
	}
	for _, want := range []string{"id -u", "--network none", "the job user is not root", "koficodedat/idem/setup@" + goldenSha, `"$IMAGE:$TAG"`} {
		if !strings.Contains(wf, want) {
			t.Errorf("workflow lacks %q", want)
		}
	}
}

// A placeholder job that passed would post a green status that vouches for nothing: it must fail, and say what to do.
func TestGenericPlaceholderFailsOnPurpose(t *testing.T) {
	files := genericFiles(t, t.TempDir())
	c, err := config.Parse(files[config.FileName])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.Build(c, plan.Full, nil); err != nil {
		t.Fatalf("plan.Build refuses the skeleton: %v", err)
	}
	job := c.Jobs["check"]
	if job == nil || len(job.Steps) != 1 {
		t.Fatalf("jobs %v", c.JobOrder)
	}
	var stderr bytes.Buffer
	cmd := exec.Command("sh", "-c", job.Steps[0].Run)
	cmd.Stderr = &stderr
	err = cmd.Run()
	if _, ok := err.(*exec.ExitError); !ok {
		t.Fatalf("the placeholder step must exit non-zero, got %v", err)
	}
	if !strings.Contains(stderr.String(), "no checks are defined yet") || !strings.Contains(stderr.String(), ".idem.yml") {
		t.Errorf("message %q", stderr.String())
	}
}

func TestGenericDockerfileIsChecked(t *testing.T) {
	dir := t.TempDir()
	files := genericFiles(t, dir)
	os.MkdirAll(filepath.Join(dir, ".idem"), 0o755)
	os.WriteFile(filepath.Join(dir, ".idem/Dockerfile"), files[".idem/Dockerfile"], 0o644)
	// No .nvmrc, package.json or lockfile: the pnpm check would fail on every one of them.
	if err := CheckDockerfile(os.DirFS(dir)); err != nil {
		t.Errorf("generic Dockerfile: %v", err)
	}
	df := string(files[".idem/Dockerfile"])
	for _, want := range []string{"# idem-profile: generic\n", "FROM debian:bookworm-slim@sha256:", "\nUSER gate\n", "\nWORKDIR /work\n"} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
	if strings.Contains(df, "USER root") {
		t.Error("the image must not run jobs as root")
	}
}
