package initcmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckDockerfile(t *testing.T) {
	dir := fixture(t, `"test":"x"`, true)
	files, _, err := generate(dir, "o", "r", "main")
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, ".idem"), 0o755)
	os.WriteFile(filepath.Join(dir, ".idem/Dockerfile"), files[".idem/Dockerfile"], 0o644)
	if err := CheckDockerfile(os.DirFS(dir)); err != nil {
		t.Fatalf("fresh Dockerfile: %v", err)
	}
	os.WriteFile(filepath.Join(dir, ".nvmrc"), []byte("22.1.0\n"), 0o644)
	if err := CheckDockerfile(os.DirFS(dir)); err == nil || !strings.Contains(err.Error(), ".nvmrc says 22.1.0") {
		t.Errorf("node bump not caught: %v", err)
	}
	os.WriteFile(filepath.Join(dir, ".nvmrc"), []byte("24.19.0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte(strings.Replace(lockWithPlaywright, "version: 1.65.1", "version: 1.66.0", 1)), 0o644)
	if err := CheckDockerfile(os.DirFS(dir)); err == nil || !strings.Contains(err.Error(), "resolves 1.66.0") {
		t.Errorf("playwright bump not caught: %v", err)
	}
	os.WriteFile(filepath.Join(dir, ".idem/Dockerfile"), []byte("FROM something\n"), 0o644)
	if err := CheckDockerfile(os.DirFS(dir)); err != nil {
		t.Errorf("a hand-written Dockerfile is its owner's: %v", err)
	}
}

// A Dockerfile written before profiles has the init marker and no profile line: it is checked as pnpm. One that
// names a profile is checked by that profile, and one that names a profile this idem lacks is refused.
func TestCheckDockerfileDispatch(t *testing.T) {
	dir := fixture(t, `"test":"x"`, true)
	files, _, err := generate(dir, "o", "r", "main")
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, ".idem"), 0o755)
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, ".idem/Dockerfile"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, ".nvmrc"), []byte("22.1.0\n"), 0o644) // makes the pnpm check fail
	withLine := string(files[".idem/Dockerfile"])
	withoutLine := strings.Replace(withLine, pnpmProfileLine, "", 1)

	write(withLine)
	if err := CheckDockerfile(os.DirFS(dir)); err == nil || !strings.Contains(err.Error(), ".nvmrc says 22.1.0") {
		t.Errorf("a pnpm Dockerfile with the profile line: %v", err)
	}
	write(withoutLine)
	if err := CheckDockerfile(os.DirFS(dir)); err == nil || !strings.Contains(err.Error(), ".nvmrc says 22.1.0") {
		t.Errorf("a Dockerfile with no profile line must be checked as pnpm: %v", err)
	}
	write(strings.Replace(withLine, pnpmProfileLine, "# idem-profile: nosuch\n", 1))
	if err := CheckDockerfile(os.DirFS(dir)); err == nil || !strings.Contains(err.Error(), `"nosuch"`) || !strings.Contains(err.Error(), "newer idem") {
		t.Errorf("an unknown profile: %v", err)
	}
	// Without the marker the Dockerfile is the owner's, whatever it says.
	write("# idem-profile: nosuch\nFROM something\n")
	if err := CheckDockerfile(os.DirFS(dir)); err != nil {
		t.Errorf("a hand-written Dockerfile is its owner's: %v", err)
	}
}
