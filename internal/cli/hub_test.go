package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/paths"
)

// recRunner records the commands the CLI asks to run. Tests never run launchctl or systemctl.
type recRunner struct {
	mu    sync.Mutex
	calls [][]string
	err   error
}

func (r *recRunner) Run(_ context.Context, name string, args ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{name}, args...))
	return r.err
}

func (r *recRunner) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, c := range r.calls {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

// hubRig is a hub command on a scratch home and state directory.
type hubRig struct {
	t      *testing.T
	env    hubEnv
	runner *recRunner
	state  string
	out    bytes.Buffer
	errOut bytes.Buffer
}

func shortTemp(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "ich")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func newHubRig(t *testing.T) *hubRig {
	t.Helper()
	state := shortTemp(t)
	t.Setenv(paths.EnvStateDir, state)
	r := &hubRig{t: t, runner: &recRunner{}, state: state}
	real := "/opt/homebrew/Cellar/idem/0.5.0/bin/idem"
	link := "/opt/homebrew/bin/idem"
	r.env = hubEnv{
		GOOS: "darwin", Home: t.TempDir(), UID: 501, TmpDir: "/var/folders/ab/cd/T",
		Exe: func() (string, error) { return real, nil },
		Eval: func(p string) (string, error) {
			if p == link {
				return real, nil
			}
			return p, nil
		},
		Runner: r.runner, StartWait: 150 * time.Millisecond,
	}
	return r
}

// run executes `idem hub <args>` and returns the error.
func (r *hubRig) run(args ...string) error {
	r.t.Helper()
	r.out.Reset()
	r.errOut.Reset()
	cmd := newHubWith(r.env)
	cmd.SetArgs(args)
	cmd.SetOut(&r.out)
	cmd.SetErr(&r.errOut)
	return cmd.ExecuteContext(context.Background())
}

func codeOf(err error) int {
	var e *ExitError
	if errors.As(err, &e) {
		return e.Code
	}
	if err != nil {
		return -1
	}
	return 0
}

func (r *hubRig) plistPath() string { return paths.PlistPath(r.env.Home) }

func (r *hubRig) install(args ...string) {
	r.t.Helper()
	if err := r.run(append([]string{"install"}, args...)...); err != nil {
		r.t.Fatal(err)
	}
}

func TestInstallWritesThePlistAndPrintsTheOneCommandToRun(t *testing.T) {
	r := newHubRig(t)
	r.install()
	b, err := os.ReadFile(r.plistPath())
	if err != nil {
		t.Fatal(err)
	}
	// The Homebrew symlink is named, not the Cellar directory that the next upgrade removes.
	if !strings.Contains(string(b), "<string>/opt/homebrew/bin/idem</string>") || strings.Contains(string(b), "Cellar") {
		t.Errorf("plist does not name the Homebrew symlink:\n%s", b)
	}
	want := "launchctl bootstrap gui/$(id -u) " + r.plistPath()
	if !strings.Contains(r.out.String(), want) {
		t.Errorf("output must name the command to run:\n%s\nwant %q", r.out.String(), want)
	}
	if st, err := os.Stat(r.state); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("install must make the state directory (launchd does not make the log's directory): %v %v", err, st)
	}
}

// Agents are not allowed to load launchd agents; the owner runs the printed command by hand.
func TestInstallNeverRunsAnything(t *testing.T) {
	r := newHubRig(t)
	r.install()
	r.install("--binary", writeExe(t))
	if got := r.runner.lines(); len(got) != 0 {
		t.Fatalf("install ran commands: %v", got)
	}
}

func writeExe(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "idem")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstallRefusesATempBinary(t *testing.T) {
	for _, exe := range []string{
		"/var/folders/ab/cd/T/go-build3141/b001/exe/idem",
		"/var/folders/ab/cd/T/idem",
		"/tmp/idem",
	} {
		r := newHubRig(t)
		r.env.Exe = func() (string, error) { return exe, nil }
		err := r.run("install")
		if codeOf(err) != ExitUsage || !strings.Contains(err.Error(), "--binary") {
			t.Errorf("%s: got %v, want exit 2 naming --binary", exe, err)
		}
		if _, statErr := os.Stat(r.plistPath()); statErr == nil {
			t.Errorf("%s: a plist was written for a temp binary", exe)
		}
	}
}

func TestInstallAcceptsAnExplicitBinaryEvenInATempDir(t *testing.T) {
	r := newHubRig(t)
	r.env.Exe = func() (string, error) { return "/tmp/go-build1/idem", nil }
	exe := writeExe(t)
	r.install("--binary", exe)
	b, _ := os.ReadFile(r.plistPath())
	if !strings.Contains(string(b), "<string>"+exe+"</string>") {
		t.Errorf("plist does not name %s:\n%s", exe, b)
	}
}

func TestInstallChecksAnExplicitBinary(t *testing.T) {
	r := newHubRig(t)
	for _, bad := range []string{"relative/idem", filepath.Join(t.TempDir(), "missing")} {
		if err := r.run("install", "--binary", bad); codeOf(err) != ExitUsage {
			t.Errorf("%s: got %v, want exit 2", bad, err)
		}
	}
}

func TestInstallForwardsAStateDirOverrideToTheAgent(t *testing.T) {
	r := newHubRig(t) // newHubRig set IDEM_STATE_DIR
	r.install()
	b, _ := os.ReadFile(r.plistPath())
	if !strings.Contains(string(b), "<key>IDEM_STATE_DIR</key>") || !strings.Contains(string(b), r.state) {
		t.Errorf("the agent would look for a different state dir than this shell:\n%s", b)
	}
}

func TestInstallOnLinuxWritesASystemdUnit(t *testing.T) {
	r := newHubRig(t)
	r.env.GOOS = "linux"
	r.env.Exe = func() (string, error) { return "/home/alpha/bin/idem", nil }
	r.install()
	b, err := os.ReadFile(paths.SystemdUnitPath(r.env.Home))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "ExecStart=/home/alpha/bin/idem hub run") {
		t.Errorf("unit:\n%s", b)
	}
	if !strings.Contains(r.out.String(), "systemctl --user enable --now idem-hub.service") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestInstallOnAnotherSystemIsRefused(t *testing.T) {
	r := newHubRig(t)
	r.env.GOOS = "plan9"
	if err := r.run("install"); codeOf(err) != ExitUsage {
		t.Fatalf("got %v", err)
	}
}

func TestUninstallPrintsTheBootoutCommandAndKeepsTheFile(t *testing.T) {
	r := newHubRig(t)
	r.install()
	if err := r.run("uninstall"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.out.String(), "launchctl bootout gui/$(id -u)/dev.idem.hub") {
		t.Errorf("output:\n%s", r.out.String())
	}
	if _, err := os.Stat(r.plistPath()); err != nil {
		t.Errorf("the file must stay without --remove-file: %v", err)
	}
	if len(r.runner.lines()) != 0 {
		t.Errorf("uninstall ran %v", r.runner.lines())
	}
}

func TestUninstallRemoveFile(t *testing.T) {
	r := newHubRig(t)
	r.install()
	if err := r.run("uninstall", "--remove-file"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.plistPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file still there: %v", err)
	}
	if err := r.run("uninstall", "--remove-file"); err != nil {
		t.Errorf("a second uninstall must not fail: %v", err)
	}
}

func TestStartNeedsAnInstalledAgent(t *testing.T) {
	r := newHubRig(t)
	err := r.run("start")
	if codeOf(err) != ExitFailed || !strings.Contains(err.Error(), "idem hub install") {
		t.Fatalf("got %v", err)
	}
	if len(r.runner.lines()) != 0 {
		t.Errorf("ran %v", r.runner.lines())
	}
}

func TestStartKickstartsTheAgentOnce(t *testing.T) {
	r := newHubRig(t)
	r.install()
	err := r.run("start") // no hub ever answers in this test
	if codeOf(err) != ExitFailed {
		t.Fatalf("got %v, want exit 1 because the hub did not come up", err)
	}
	if got := r.runner.lines(); len(got) != 1 || got[0] != "launchctl kickstart gui/501/dev.idem.hub" {
		t.Errorf("commands %v", got)
	}
}

func TestStartLeavesARunningHubAlone(t *testing.T) {
	r := newHubRig(t)
	r.install()
	serveHello(t, r.state)
	if err := r.run("start"); err != nil {
		t.Fatal(err)
	}
	if len(r.runner.lines()) != 0 {
		t.Errorf("ran %v", r.runner.lines())
	}
	if !strings.Contains(r.out.String(), "pid 4242") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestStopAndRestart(t *testing.T) {
	r := newHubRig(t)
	r.install()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"stop"}, "launchctl kill SIGTERM gui/501/dev.idem.hub"},
		{[]string{"restart"}, "launchctl kill SIGTERM gui/501/dev.idem.hub"},
		{[]string{"restart", "--now"}, "launchctl kickstart -k gui/501/dev.idem.hub"},
	} {
		r.runner.calls = nil
		if err := r.run(c.args...); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if got := r.runner.lines(); len(got) != 1 || got[0] != c.want {
			t.Errorf("%v ran %v, want %q", c.args, got, c.want)
		}
	}
}

// The drain limit is 15 s, not "when the runs finish": the help must not promise more than the hub does.
func TestStopAndRestartHelpSayWhatHappensToRunsThatOutlastTheDrain(t *testing.T) {
	r := newHubRig(t)
	for _, name := range []string{"stop", "restart"} {
		if err := r.run(name, "--help"); err != nil {
			t.Fatal(err)
		}
		if got := r.out.String(); !strings.Contains(got, "15 s") || !strings.Contains(got, "requeue") {
			t.Errorf("%s --help must give the 15 s limit and say the rest requeue:\n%s", name, got)
		}
	}
}

func TestInstallPassesAConfigDirOverrideOn(t *testing.T) {
	r := newHubRig(t)
	t.Setenv(paths.EnvConfigDir, "/scratch/cfg")
	r.install()
	b, err := os.ReadFile(r.plistPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "<key>IDEM_CONFIG_DIR</key>") || !strings.Contains(string(b), "/scratch/cfg") {
		t.Errorf("the service file does not carry the override:\n%s", b)
	}
}

func TestStopReportsALaunchctlFailure(t *testing.T) {
	r := newHubRig(t)
	r.install()
	r.runner.err = errors.New("Could not find service")
	if err := r.run("stop"); codeOf(err) != ExitFailed || !strings.Contains(err.Error(), "Could not find service") {
		t.Fatalf("got %v", err)
	}
}

// serveHello answers hello, health and queue on the state dir's socket like a minimal hub.
func serveHello(t *testing.T, state string) {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(state, "hub.sock"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/hello", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Hello{Proto: api.Proto, Version: "0.0.0-dev", Binary: "/opt/homebrew/bin/idem", PID: 4242,
			Checks: []api.Check{{Name: "docker", OK: false, Detail: "not answering"}}})
	})
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Health{Proto: api.Proto, Queued: 2, Active: 1, Outbox: 3})
	})
	hs := &http.Server{Handler: mux}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
}

func TestStatusOfARunningHub(t *testing.T) {
	r := newHubRig(t)
	serveHello(t, r.state)
	if err := r.run("status"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"running", "pid 4242", "/opt/homebrew/bin/idem", "2 queued", "1 working", "3 posts waiting", "docker", "not answering"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, r.out.String())
		}
	}
}

func TestStatusOfAHubThatIsNotRunningExitsOne(t *testing.T) {
	r := newHubRig(t)
	err := r.run("status")
	if codeOf(err) != ExitFailed {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(r.out.String()+err.Error(), "not running") {
		t.Errorf("output %q error %v", r.out.String(), err)
	}
}

func TestLogsShowsTheLastLines(t *testing.T) {
	r := newHubRig(t)
	var sb strings.Builder
	for i := 1; i <= 100; i++ {
		sb.WriteString("line " + strings.Repeat("x", i%7) + "\n")
	}
	sb.WriteString("the last line\n")
	if err := os.WriteFile(paths.Log(r.state), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.run("logs", "-n", "3"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(r.out.String(), "\n"), "\n")
	if len(lines) != 3 || lines[2] != "the last line" {
		t.Errorf("got %q", lines)
	}
}

func TestLogsWithNoLogFile(t *testing.T) {
	r := newHubRig(t)
	if err := r.run("logs"); codeOf(err) != ExitFailed {
		t.Fatalf("got %v", err)
	}
}

// ---- add and remove ----

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newGitRepo(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "init", "-q")
	return dir
}

func TestAddAndRemoveSetTheRepoConfig(t *testing.T) {
	r := newHubRig(t)
	repo := newGitRepo(t)
	if err := r.run("add", "--repo", repo); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, repo, "config", "--file", filepath.Join(repo, ".git", "config"), "idem.hub"); got != "true" {
		t.Errorf("idem.hub = %q", got)
	}
	if err := r.run("add", "--repo", repo); err != nil {
		t.Errorf("a second add must be harmless: %v", err)
	}
	if err := r.run("remove", "--repo", repo); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", repo, "config", "--file", filepath.Join(repo, ".git", "config"), "--get", "idem.hub")
	if out, err := cmd.Output(); err == nil {
		t.Errorf("idem.hub still set: %s", out)
	}
	if err := r.run("remove", "--repo", repo); err != nil {
		t.Errorf("removing what is not set must be harmless: %v", err)
	}
}

func TestAddFromALinkedWorktreeWritesTheCommonConfig(t *testing.T) {
	r := newHubRig(t)
	repo := newGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "-c", "user.name=alpha", "-c", "user.email=a@example.com", "commit", "-q", "-m", "one")
	wt := filepath.Join(t.TempDir(), "wt")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "side", wt)
	if err := r.run("add", "--repo", wt); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, repo, "config", "--file", filepath.Join(repo, ".git", "config"), "idem.hub"); got != "true" {
		t.Errorf("the main repo's config lacks idem.hub: %q", got)
	}
}

func TestAddOutsideARepoFails(t *testing.T) {
	r := newHubRig(t)
	if err := r.run("add", "--repo", t.TempDir()); codeOf(err) != ExitUsage {
		t.Fatalf("got %v", err)
	}
}
