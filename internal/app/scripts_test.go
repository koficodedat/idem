package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stubIdem writes an `idem` that prints a line and exits with code, and returns its directory.
func stubIdem(t *testing.T, code int) string {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf("#!/bin/sh\necho \"stub idem $*\"\nexit %d\n", code)
	if err := os.WriteFile(filepath.Join(dir, "idem"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The pre-push hook hands idem's exit code to git, and git cancels the push on any non-zero code. Exit 3
// (the machine had no room, a clock stopped a job: nothing was tested) must block the push like 1 and 2.
func TestPrePushScriptPassesTheExitCodeToGit(t *testing.T) {
	for _, code := range []int{0, 1, 2, 3} {
		c := struct{ code int }{code}
		t.Run(fmt.Sprintf("exit%d", c.code), func(t *testing.T) {
			script := filepath.Join(t.TempDir(), "pre-push")
			if err := os.WriteFile(script, []byte(HookScripts["pre-push"]), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", script, "origin", "https://example.com/o/r.git")
			cmd.Env = append(os.Environ(), "PATH="+stubIdem(t, c.code)+":/usr/bin:/bin")
			out, err := cmd.CombinedOutput()
			got := 0
			if ee, ok := err.(*exec.ExitError); ok {
				got = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if got != c.code {
				t.Errorf("hook exit %d, want %d\n%s", got, c.code, out)
			}
			if !strings.Contains(string(out), "stub idem hook pre-push origin") {
				t.Errorf("hook did not run idem hook pre-push: %q", out)
			}
		})
	}
}

// The same through real git: a push whose gate exits 3 sends nothing to the remote.
func TestPushIsCancelledWhenTheGateExits(t *testing.T) {
	for _, c := range []struct {
		code    int
		blocked bool
	}{{0, false}, {1, true}, {2, true}, {3, true}} {
		t.Run(fmt.Sprintf("exit%d", c.code), func(t *testing.T) {
			e := setupEnv(t, nil, false)
			e.commit("ahead")
			for i, v := range e.vars {
				if strings.HasPrefix(v, "PATH=") {
					e.vars[i] = "PATH=" + stubIdem(t, c.code) + ":" + strings.TrimPrefix(v, "PATH=")
				}
			}
			out, err := e.git("push", "origin", "main")
			if c.blocked && err == nil {
				t.Errorf("push went out although the gate exited %d\n%s", c.code, out)
			}
			if !c.blocked && err != nil {
				t.Errorf("push blocked although the gate exited 0: %v\n%s", err, out)
			}
			local := e.mustGit("rev-parse", "HEAD")
			remote, _ := exec.Command("git", "-C", e.remote, "rev-parse", "main").Output()
			if pushed := strings.TrimSpace(string(remote)) == local; pushed == c.blocked {
				t.Errorf("exit %d: remote has the commit = %v", c.code, pushed)
			}
		})
	}
}
