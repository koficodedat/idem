package cli

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/initcmd"
)

// initRepo makes a git repo with a GitHub origin and the given files, and makes it the working directory.
func initRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"remote", "add", "origin", "https://github.com/o/r.git"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	for p, s := range files {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wd, _ := os.Getwd()
	os.Chdir(dir)
	t.Cleanup(func() { os.Chdir(wd) })
	oldTerm := stdinIsTerminal
	stdinIsTerminal = func(io.Reader) bool { return false } // never ask: a test run may have a real terminal
	t.Cleanup(func() { stdinIsTerminal = oldTerm })
	return dir
}

func runInit(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = Execute(append([]string{"init"}, args...), &out, &errOut)
	return code, out.String(), errOut.String()
}

var pnpmRepo = map[string]string{
	".nvmrc":         "24.19.0\n",
	"package.json":   `{"packageManager":"pnpm@12.18.0","scripts":{"test":"x"}}`,
	"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
}

func TestInitPnpmRepoNeedsNoQuestion(t *testing.T) {
	dir := initRepo(t, pnpmRepo)
	code, out, errOut := runInit(t)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "profile pnpm (found pnpm-lock.yaml)\n") {
		t.Errorf("output lacks the profile and why:\n%s", out)
	}
	df, _ := os.ReadFile(filepath.Join(dir, ".idem/Dockerfile"))
	if !strings.Contains(string(df), "# idem-profile: pnpm\n") {
		t.Errorf("Dockerfile:\n%s", df)
	}
}

func TestInitWithNoKnownLanguageWritesTheFailingSkeleton(t *testing.T) {
	dir := initRepo(t, map[string]string{"main.c": "int main(){}\n"})
	code, out, errOut := runInit(t)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "profile generic (no known language") || !strings.Contains(out, "fails on purpose") {
		t.Errorf("output:\n%s", out)
	}
	cfg, _ := os.ReadFile(filepath.Join(dir, ".idem.yml"))
	df, _ := os.ReadFile(filepath.Join(dir, ".idem/Dockerfile"))
	if !strings.Contains(string(cfg), "exit 1") || !strings.Contains(string(df), "# idem-profile: generic\n") {
		t.Errorf(".idem.yml:\n%s\nDockerfile:\n%s", cfg, df)
	}
	// `idem image check` accepts what init wrote.
	if code, _, errOut := runCmd(t, "image", "check"); code != 0 {
		t.Errorf("image check: exit %d: %s", code, errOut)
	}
}

func runCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Execute(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestInitProfileFlag(t *testing.T) {
	dir := initRepo(t, pnpmRepo)
	code, out, errOut := runInit(t, "--profile", "generic")
	if code != 0 || !strings.Contains(out, "profile generic (--profile)") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	if df, _ := os.ReadFile(filepath.Join(dir, ".idem/Dockerfile")); !strings.Contains(string(df), "# idem-profile: generic") {
		t.Errorf("--profile generic did not win over the lockfile:\n%s", df)
	}
}

func TestInitProfileFlagRefusals(t *testing.T) {
	dir := initRepo(t, map[string]string{"main.c": ""})
	for args, want := range map[string]string{"pnpm": "pnpm-lock.yaml", "nosuch": `unknown profile "nosuch"`} {
		code, _, errOut := runInit(t, "--profile", args)
		if code != ExitUsage || !strings.Contains(errOut, want) {
			t.Errorf("--profile %s: exit %d, stderr %q", args, code, errOut)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".idem.yml")); err == nil {
		t.Error("a refused init wrote files")
	}
}

type markerProfile struct{ name, marker string }

func (m markerProfile) Name() string { return m.name }
func (m markerProfile) Detect(root fs.FS) (initcmd.Match, error) {
	mt := initcmd.Match{Markers: []string{m.marker}}
	if _, err := fs.Stat(root, m.marker); err == nil {
		mt.Found, mt.Evidence = true, mt.Markers
	}
	return mt, nil
}
func (markerProfile) Plan(fs.FS, initcmd.Context) (*initcmd.Plan, error) { return nil, nil }
func (markerProfile) CheckDockerfile(fs.FS, []byte) ([]string, error)    { return nil, nil }

// Two profiles match and there is no terminal: exit 2, name --profile, write nothing.
func TestInitRefusesSeveralMatchesWithoutATerminal(t *testing.T) {
	dir := initRepo(t, map[string]string{"alpha.lock": "", "beta.mod": ""})
	old := initProfiles
	initProfiles = []initcmd.Profile{markerProfile{"alpha", "alpha.lock"}, markerProfile{"beta", "beta.mod"}}
	t.Cleanup(func() { initProfiles = old })
	code, out, errOut := runInit(t)
	if code != ExitUsage {
		t.Errorf("exit %d, want %d", code, ExitUsage)
	}
	for _, want := range []string{"alpha.lock", "beta.mod", "--profile alpha", "--profile beta"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr %q lacks %q", errOut, want)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 3 { // .git and the two markers
		t.Errorf("init wrote files: %v\n%s", entries, out)
	}
}

func TestPromptProfile(t *testing.T) {
	cands := []initcmd.Candidate{
		{Profile: markerProfile{"alpha", "a"}, Evidence: []string{"a"}},
		{Profile: markerProfile{"beta", "b"}, Evidence: []string{"b", "c"}},
	}
	var out bytes.Buffer
	p, err := promptProfile(strings.NewReader("2\n"), &out, cands)
	if err != nil || p.Name() != "beta" {
		t.Errorf("got %v, %v", p, err)
	}
	if !strings.Contains(out.String(), "1) alpha (a)") || !strings.Contains(out.String(), "2) beta (b, c)") {
		t.Errorf("prompt:\n%s", out.String())
	}
	if p, err := promptProfile(strings.NewReader("x\n0\n3\n1\n"), &out, cands); err != nil || p.Name() != "alpha" {
		t.Errorf("a bad answer must ask again: %v, %v", p, err)
	}
	if _, err := promptProfile(strings.NewReader(""), &out, cands); err == nil || !strings.Contains(err.Error(), "--profile") {
		t.Errorf("end of input: %v", err)
	}
	if _, err := promptProfile(strings.NewReader("7"), &out, cands); err == nil {
		t.Error("an out of range answer at end of input was accepted")
	}
}
