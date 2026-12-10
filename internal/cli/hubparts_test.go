package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/config"
	"github.com/koficodedat/idem/internal/hub/gh"
	"github.com/koficodedat/idem/internal/hub/paths"
	"github.com/koficodedat/idem/internal/hub/worker"
)

// fakeDockerOnPath puts a `docker` first on PATH that logs its arguments and says the daemon is not answering to
// `version`, and returns the log file.
func fakeDockerOnPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\n" +
		"case \"$1\" in\nversion) echo 'Cannot connect to the Docker daemon' >&2; exit 1;;\nesac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// The factory builds the real worker and the real poster, on the state directory a shell's sync runs use.
func TestTheHubPartsAreTheRealWorkerAndPoster(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	parts, err := newHubParts(config.Defaults(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := parts.Worker.(*worker.Worker); !ok {
		t.Errorf("worker %T", parts.Worker)
	}
	p, ok := parts.Poster.(*gh.Poster)
	if !ok {
		t.Fatalf("poster %T", parts.Poster)
	}
	if parts.Recover == nil || parts.SelfCheck == nil || parts.Close == nil || parts.Health == nil {
		t.Errorf("recover %v, self-check %v, close %v, health %v", parts.Recover != nil, parts.SelfCheck != nil, parts.Close != nil, parts.Health != nil)
	}
	if want := app.StateDir(); parts.WorkState != want {
		t.Errorf("the worker's state %q is not the sync runs' %q", parts.WorkState, want)
	}
	parts.Close()
	_ = p
}

// `idem hub run`, with the real factory and a Docker that does not answer: the hub clears what an earlier hub left
// behind at start, and says in hello that Docker is down.
func TestHubRunRecoversAtStartAndReportsTheSelfChecks(t *testing.T) {
	r := newHubRig(t)
	t.Setenv(paths.EnvConfigDir, t.TempDir())
	t.Setenv("XDG_STATE_HOME", shortTemp(t))
	t.Setenv("GH_TOKEN", "token")
	log := fakeDockerOnPath(t)
	startRun(t, r) // no withParts: the real worker and poster
	waitHello(t, r.state)
	// The self-checks run in the background: hello says "checking" until the first result is in.
	var hello client.HelloResult
	for i := 0; i < 1500; i++ {
		var err error
		_, hello, err = client.Connect(context.Background(), client.Options{Socket: filepath.Join(r.state, "hub.sock"), HelloTimeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if len(hello.Hello.Checks) > 0 && hello.Hello.Checks[0].Name != "self-check" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	checks := map[string]bool{}
	for _, c := range hello.Hello.Checks {
		checks[c.Name] = c.OK
	}
	for _, name := range []string{"path", "docker", "github-token", "disk-state"} {
		if _, ok := checks[name]; !ok {
			t.Errorf("hello has no %q check: %+v", name, hello.Hello.Checks)
		}
	}
	if checks["docker"] {
		t.Errorf("a Docker that does not answer is reported as fine: %+v", hello.Hello.Checks)
	}
	raw, _ := os.ReadFile(log)
	if !strings.Contains(string(raw), "ps -a") {
		t.Errorf("the hub did not look for leftovers at start; docker was run with:\n%s", raw)
	}
}
