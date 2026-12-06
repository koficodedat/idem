package docker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDocker is a docker stand-in: `run` prints runErr to stderr and exits runCode; `inspect` prints state, or
// fails with "No such object" when state is empty, or with the rest of state when it starts with "!".
func fakeDocker(t *testing.T, runCode, runErr, state string) *CLI {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "docker")
	inspect := "echo '" + state + "'"
	switch {
	case state == "":
		inspect = "echo 'Error: No such object: x' >&2; exit 1"
	case strings.HasPrefix(state, "!"):
		inspect = "echo '" + state[1:] + "' >&2; exit 1"
	}
	script := "#!/bin/sh\ncase \"$1\" in\n" +
		"  run) echo 'job output'; printf '%s\\n' '" + runErr + "' >&2; exit " + runCode + " ;;\n" +
		"  inspect) " + inspect + " ;;\n" +
		"esac\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &CLI{Bin: bin, Host: "test"}
}

// `docker run` exits 125 for its own errors, and a step may exit 125, 126 or 127 itself. idem's containers run
// with --init, so a missing or non-executable command is a started container that exited 127 or 126: the step's
// own failure. Only a container that was never made, or was left in "created", did not start.
func TestRunTellsAContainerThatNeverStartedFromAStepsExitCode(t *testing.T) {
	tooPrecise := `invalid argument "1.5087000000000002" for "--cpus" flag: value is too precise`
	noDaemon := "!" + newCLINoDaemon
	mountFailed := `docker: Error response from daemon: failed to create task for container: error mounting "/x" to rootfs at "/etc/passwd": not a directory`
	for _, c := range []struct {
		name, code, stderr, state string
		want                      int
		start                     string // the StartError message, "" when the step's own exit code
	}{
		{"docker refused a flag", "125", tooPrecise, "", 125, tooPrecise},
		{"the runtime could not set the container up", "125", mountFailed, "created 127", 125, `Error response from daemon: failed to create task for container: error mounting "/x" to rootfs at "/etc/passwd": not a directory`},
		{"a container left in created", "127", "docker: Error response from daemon: exec failed", "created 127", 127, "Error response from daemon: exec failed"},
		{"a step's own 125", "125", "", "exited 125", 125, ""},
		{"a step's own 126", "126", "", "exited 126", 126, ""},
		{"a step's own 127", "127", "sh: nosuch: not found", "exited 127", 127, ""},
		{"no shell in the image (--init started)", "127", "[FATAL tini (7)] exec sh failed: No such file or directory", "exited 127", 127, ""},
		{"a step's own 1", "1", "test failed", "exited 1", 1, ""},
		// The daemon cannot be reached, so neither can inspect: idem cannot claim the step failed.
		{"no daemon, older CLI (125)", "125", "docker: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?", noDaemon, 125, "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?"},
		{"no daemon, newer CLI (1)", "1", newCLINoDaemon, noDaemon, 1, newCLINoDaemon},
		{"126, state unknown, docker's own error", "126", "docker: Error response from daemon: exec failed", noDaemon, 126, "Error response from daemon: exec failed"},
		{"127, state unknown, the step's own output", "127", "sh: nosuch: not found", noDaemon, 127, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := fakeDocker(t, c.code, c.stderr, c.state)
			var log bytes.Buffer
			code, err := d.Run(context.Background(), RunSpec{Name: "idem-r-a-0", Image: "i", Script: "x", NetHolder: "h"}, &log)
			var se *StartError
			switch {
			case c.start == "" && (err != nil || code != c.want):
				t.Errorf("code %d err %v, want the step's own exit %d", code, err, c.want)
			case c.start != "" && (!errors.As(err, &se) || se.Code != c.want || se.Msg != c.start):
				t.Errorf("code %d err %#v, want a StartError %d %q", code, err, c.want, c.start)
			case c.start != "" && !strings.HasPrefix(err.Error(), "docker could not start the container"):
				t.Errorf("message %q", err)
			}
			// Docker's stderr still reaches the job's log, with its stdout.
			if !strings.Contains(log.String(), "job output") || (c.stderr != "" && !strings.Contains(log.String(), c.stderr)) {
				t.Errorf("log %q", log.String())
			}
		})
	}
}

// A 125 from a container that did start (it still runs, say) is Docker failing, but not before the start: the
// generic error, not a StartError.
func TestRun125AfterTheStartIsNotAStartError(t *testing.T) {
	d := fakeDocker(t, "125", "docker: connection lost", "running 0")
	code, err := d.Run(context.Background(), RunSpec{Name: "idem-r-a-0", Image: "i", Script: "x", NetHolder: "h"}, &bytes.Buffer{})
	var se *StartError
	if code != 125 || err == nil || errors.As(err, &se) {
		t.Errorf("code %d err %v", code, err)
	}
}

// newCLINoDaemon is what docker 29 prints, exiting 1, when it cannot reach its daemon.
const newCLINoDaemon = "failed to connect to the docker API at unix:///nonexistent.sock; check if the path is correct and if the daemon is running: dial unix /nonexistent.sock: connect: no such file or directory"
