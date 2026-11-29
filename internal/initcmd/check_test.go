package initcmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckDockerfile(t *testing.T) {
	dir := fixture(t, `"test":"x"`, true)
	d, _ := Detect(dir, "o", "r", "main")
	files, _ := d.Files("0.1.0", "abc", "0.1.0")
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
