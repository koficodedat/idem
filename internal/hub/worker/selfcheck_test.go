package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
)

// binDir has fake docker, gh and git programs and is the only directory on PATH. docker answers `context show` with
// ctx and `version` with a platform, unless it is down. gh prints a token, unless it is logged out.
func binDir(t *testing.T, ctx string, dockerDown, loggedOut bool) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	docker := `case "$1" in context) echo ` + ctx + `;; version) echo linux/arm64;; esac`
	if dockerDown {
		docker = `echo 'Cannot connect to the Docker daemon' >&2; exit 1`
	}
	write("docker", docker)
	if loggedOut {
		write("gh", "exit 1")
	} else {
		write("gh", "echo gho_secret_token_value")
	}
	write("git", "exit 0")
	t.Setenv("PATH", dir)
	t.Setenv("GH_TOKEN", "")
	return dir
}

// dockerConfig makes a docker config directory whose current context is ctx, as a shell sees it.
func dockerConfig(t *testing.T, ctx string) {
	t.Helper()
	dir := t.TempDir()
	body := `{"currentContext": "` + ctx + `"}`
	if ctx == "" {
		body = `{}`
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "")
}

func byName(checks []api.Check) map[string]api.Check {
	m := map[string]api.Check{}
	for _, c := range checks {
		m[c.Name] = c
	}
	return m
}

func TestSelfCheckPassesOnAHealthyMachine(t *testing.T) {
	binDir(t, "desktop-linux", false, false)
	dockerConfig(t, "desktop-linux")
	got := SelfCheck(context.Background(), SelfCheckOptions{StateDir: t.TempDir(), GitDirs: []string{t.TempDir()}})
	m := byName(got)
	for _, name := range []string{"path", "docker", "docker-context", "github-token", "disk-state", "disk-git"} {
		c, ok := m[name]
		if !ok || !c.OK {
			t.Errorf("check %s: %+v", name, c)
		}
	}
	for _, c := range got {
		if strings.Contains(c.Detail, "gho_secret_token_value") {
			t.Errorf("the token is in the detail of %s: %q", c.Name, c.Detail)
		}
	}
}

// The hub started by launchd has a bare PATH: the check says which program is missing and what PATH was.
func TestSelfCheckNamesAProgramNotOnThePath(t *testing.T) {
	dir := binDir(t, "desktop-linux", false, false)
	if err := os.Remove(filepath.Join(dir, "gh")); err != nil {
		t.Fatal(err)
	}
	dockerConfig(t, "desktop-linux")
	m := byName(SelfCheck(context.Background(), SelfCheckOptions{StateDir: t.TempDir()}))
	c := m["path"]
	if c.OK || !strings.Contains(c.Detail, "gh") || strings.Contains(c.Detail, "docker not") {
		t.Errorf("path check %+v", c)
	}
	if m["github-token"].OK {
		t.Errorf("a token without gh on the path: %+v", m["github-token"])
	}
}

func TestSelfCheckSaysDockerIsDown(t *testing.T) {
	binDir(t, "desktop-linux", true, false)
	dockerConfig(t, "desktop-linux")
	m := byName(SelfCheck(context.Background(), SelfCheckOptions{StateDir: t.TempDir()}))
	if c := m["docker"]; c.OK || !strings.Contains(c.Detail, "Cannot connect") {
		t.Errorf("docker check %+v", c)
	}
}

// The hub must use the Docker the shell uses, or an image pulled in the shell is not there for the hub.
func TestSelfCheckCatchesADifferentDockerContext(t *testing.T) {
	binDir(t, "colima", false, false) // what the hub's docker answers
	dockerConfig(t, "desktop-linux")  // what a shell's docker uses
	c := byName(SelfCheck(context.Background(), SelfCheckOptions{StateDir: t.TempDir()}))["docker-context"]
	if c.OK || !strings.Contains(c.Detail, "colima") || !strings.Contains(c.Detail, "desktop-linux") {
		t.Errorf("context check %+v", c)
	}
}

func TestSelfCheckNeedsAGitHubToken(t *testing.T) {
	binDir(t, "desktop-linux", false, true)
	dockerConfig(t, "desktop-linux")
	if c := byName(SelfCheck(context.Background(), SelfCheckOptions{StateDir: t.TempDir()}))["github-token"]; c.OK || !strings.Contains(c.Detail, "gh auth login") {
		t.Errorf("token check %+v", c)
	}
	t.Setenv("GH_TOKEN", "a-token") // the environment is enough
	if c := byName(SelfCheck(context.Background(), SelfCheckOptions{StateDir: t.TempDir()}))["github-token"]; !c.OK {
		t.Errorf("token check with GH_TOKEN %+v", c)
	}
}

// Under 2 GiB free on the state or the git volume is a warning, with the figure.
func TestSelfCheckWarnsOnLowDisk(t *testing.T) {
	binDir(t, "desktop-linux", false, false)
	dockerConfig(t, "desktop-linux")
	m := byName(SelfCheck(context.Background(), SelfCheckOptions{StateDir: t.TempDir(), GitDirs: []string{t.TempDir()}, MinFree: 1 << 60}))
	for _, name := range []string{"disk-state", "disk-git"} {
		if c := m[name]; c.OK || !strings.Contains(c.Detail, "GiB free") {
			t.Errorf("%s: %+v", name, c)
		}
	}
	// A state directory that does not exist yet is judged by the nearest directory that does.
	m = byName(SelfCheck(context.Background(), SelfCheckOptions{StateDir: filepath.Join(t.TempDir(), "a", "b")}))
	if c := m["disk-state"]; !c.OK {
		t.Errorf("a new state dir: %+v", c)
	}
}

func TestDefaultMinimumFreeIsTwoGiB(t *testing.T) {
	if (SelfCheckOptions{}).minFree() != 2<<30 {
		t.Error("the default is not 2 GiB")
	}
}
