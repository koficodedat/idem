package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitNeverWritesThroughASymlink(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	run := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("remote", "add", "origin", "https://github.com/o/r.git")
	os.WriteFile(filepath.Join(dir, ".nvmrc"), []byte("24.19.0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"packageManager":"pnpm@12.18.0","scripts":{"test":"x"}}`), 0o644)
	os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o644)
	os.Symlink(outside, filepath.Join(dir, ".github"))
	wd, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(wd)
	var out, errOut bytes.Buffer
	code := Execute([]string{"init"}, &out, &errOut)
	if code == 0 {
		t.Fatalf("init wrote through a symlinked .github:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(outside, "workflows", "idem-image.yml")); err == nil {
		t.Error("a file was written outside the repository")
	}
	if !strings.Contains(errOut.String(), "escapes") {
		t.Errorf("stderr %q", errOut.String())
	}
}

// The template writes `heavy: true`, which idem before 0.4 rejects: a development build writes 0.4.0 as the minimum.
func TestInitMinimumReadsTheTemplatesKeys(t *testing.T) {
	for v, want := range map[string]string{"0.0.0-dev": "0.4.0", "0.4.0": "0.4.0", "0.5.2": "0.5.2", "0.5.0-dev": "0.5.0"} {
		if got := initMinimum(v); got != want {
			t.Errorf("initMinimum(%q) = %q, want %q", v, got, want)
		}
	}
}
