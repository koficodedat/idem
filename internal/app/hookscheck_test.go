package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hooksRepo is a throwaway repo with its own (empty) global git config, and the App opened on it.
func hooksRepo(t *testing.T) (*App, string, string) {
	t.Helper()
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	a, err := Open(dir, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	return a, dir, global
}

func writeHook(t *testing.T, dir, name string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(HookScripts[name]), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, name), mode); err != nil {
		t.Fatal(err)
	}
}

func setHooksPath(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"config"}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git config %v: %v\n%s", args, err, out)
	}
}

func TestCheckHooksUnset(t *testing.T) {
	a, _, _ := hooksRepo(t)
	h := a.CheckHooks()
	if h.Path != "" || h.Problem == "" {
		t.Errorf("unset: %+v", h)
	}
}

// A repo that moved leaves core.hooksPath pointing at a directory that is gone: git skips the hook silently.
func TestCheckHooksMissingDirectory(t *testing.T) {
	a, dir, _ := hooksRepo(t)
	setHooksPath(t, "--file", filepath.Join(dir, ".git", "config"), "core.hooksPath", "/nonexistent/old-checkout/.githooks")
	h := a.CheckHooks()
	if h.Problem == "" || !strings.Contains(h.Problem, "does not exist") {
		t.Errorf("missing directory: %+v", h)
	}
}

func TestCheckHooksPrePushMissingOrNotExecutable(t *testing.T) {
	a, dir, _ := hooksRepo(t)
	hooks := filepath.Join(dir, ".githooks")
	setHooksPath(t, "--file", filepath.Join(dir, ".git", "config"), "core.hooksPath", ".githooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if h := a.CheckHooks(); !strings.Contains(h.Problem, "no pre-push") {
		t.Errorf("empty directory: %+v", h)
	}
	writeHook(t, hooks, "pre-push", 0o644)
	if h := a.CheckHooks(); !strings.Contains(h.Problem, "not executable") {
		t.Errorf("not executable: %+v", h)
	}
}

// What `idem init` leaves behind passes, and a relative path is read from the checkout's top level.
func TestCheckHooksRelativePathFromInstall(t *testing.T) {
	a, _, _ := hooksRepo(t)
	if _, err := a.InstallHooks(".githooks", false); err != nil {
		t.Fatal(err)
	}
	h := a.CheckHooks()
	if h.Problem != "" || h.NoRefTx {
		t.Errorf("installed hooks: %+v", h)
	}
}

// A hooks directory shared by every repo (core.hooksPath in the global config, with only a pre-push) is a good setup.
func TestCheckHooksSharedGlobalDirectory(t *testing.T) {
	a, _, global := hooksRepo(t)
	shared := filepath.Join(t.TempDir(), "hooks")
	writeHook(t, shared, "pre-push", 0o755)
	setHooksPath(t, "--file", global, "core.hooksPath", shared)
	h := a.CheckHooks()
	if h.Problem != "" {
		t.Errorf("shared directory: %+v", h)
	}
	if !h.NoRefTx {
		t.Errorf("a shared directory without reference-transaction should say so: %+v", h)
	}
}

func TestCheckHooksTildePath(t *testing.T) {
	a, _, global := hooksRepo(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeHook(t, filepath.Join(home, "hooks"), "pre-push", 0o755)
	setHooksPath(t, "--file", global, "core.hooksPath", "~/hooks")
	if h := a.CheckHooks(); h.Problem != "" {
		t.Errorf("~ path: %+v", h)
	}
}
