package initcmd

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/config"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata/golden")

const goldenSha = "0123456789abcdef0123456789abcdef01234567"

// goldenCase is a pnpm repo init is run on. The files init writes for it are pinned in testdata/golden/<name>.
type goldenCase struct {
	name       string
	scripts    string
	playwright bool
	ci         string // contents of .github/workflows/ci.yml; "" writes none
}

var goldenCases = []goldenCase{
	{"pnpm-plain", `"lint":"x","test":"x"`, false, ""},
	{"pnpm-full", `"check":"biome check .","typecheck":"tsc","test":"vitest run","test:sim":"x","build":"vite build"`, false, ""},
	{"pnpm-playwright-flags", `"test":"vitest run","build":"vite build","e2e":"playwright test --trace off"`, true, ""},
	{"pnpm-ci-steps", `"check":"x","test":"x"`, true,
		"jobs:\n  ci:\n    steps:\n      - run: pnpm install --frozen-lockfile\n      - run: pnpm run check\n      - run: |\n          multi\n          line\n      - run: pnpm audit\n"},
}

func (c goldenCase) files(t *testing.T, branch string) map[string][]byte {
	t.Helper()
	t.Setenv("TZ", "UTC")
	dir := fixture(t, c.scripts, c.playwright)
	ci := filepath.Join(dir, ".github", "workflows", "ci.yml")
	if c.ci == "" {
		os.Remove(ci)
	} else if err := os.WriteFile(ci, []byte(c.ci), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := Detect(dir, "alpha", "beta", branch)
	if err != nil {
		t.Fatal(err)
	}
	files, err := d.Files("0.4.0", goldenSha, "0.4.0")
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// checkGolden compares got with the file at path. A difference is a review flag: it changes what `idem init`
// writes, and for a Dockerfile it changes the image inputs hash of every repo that runs init again.
func checkGolden(t *testing.T, path string, got []byte) {
	t.Helper()
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(got, want) {
		return
	}
	gl, wl := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := 0; i < len(gl) || i < len(wl); i++ {
		g, w := "(end of file)", "(end of file)"
		if i < len(gl) {
			g = gl[i]
		}
		if i < len(wl) {
			w = wl[i]
		}
		if g != w {
			t.Errorf("%s differs from init's output at line %d:\n  golden: %s\n  init:   %s\nIf the change is meant, run go test ./internal/initcmd -update and review the diff.", path, i+1, w, g)
			return
		}
	}
}

func TestInitGolden(t *testing.T) {
	for _, c := range goldenCases {
		t.Run(c.name, func(t *testing.T) {
			files := c.files(t, "main")
			if len(files) != 3 {
				t.Errorf("init writes %d files, want 3", len(files))
			}
			for _, p := range []string{config.FileName, ".idem/Dockerfile"} {
				checkGolden(t, filepath.Join("testdata", "golden", c.name, p), files[p])
			}
		})
	}
}

// The image workflow does not depend on the repo's scripts, only on its name, default branch and the release.
// The golden file is for `main`; another default branch changes exactly the two places that name it.
func TestInitGoldenWorkflow(t *testing.T) {
	const wf = ".github/workflows/idem-image.yml"
	checkGolden(t, filepath.Join("testdata", "golden", "workflow-main.yml"), goldenCases[0].files(t, "main")[wf])

	main, err := os.ReadFile(filepath.Join("testdata", "golden", "workflow-main.yml"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer(`branches: ["main"]`, `branches: ["trunk"]`, "refs/heads/main)", "refs/heads/trunk)").Replace(string(main))
	if got := goldenCases[0].files(t, "trunk")[wf]; string(got) != want {
		t.Errorf("a default branch of trunk changes more than the two lines that name it:\n%s", got)
	}
}
