package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/config"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/paths"
)

// withParts swaps the seam the worker PR fills in, and records how it was called.
func withParts(t *testing.T) *[]config.Config {
	t.Helper()
	var seen []config.Config
	old := newHubParts
	newHubParts = func(cfg config.Config, _ string) (HubParts, error) {
		seen = append(seen, cfg)
		return HubParts{Worker: hubtest.NewWorker(), Poster: &hubtest.GitHub{}}, nil
	}
	t.Cleanup(func() { newHubParts = old })
	return &seen
}

func startRun(t *testing.T, r *hubRig) (cancel context.CancelFunc, done chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan error, 1)
	cmd := newHubWith(r.env)
	cmd.SetArgs([]string{"run"})
	cmd.SetOut(&r.out)
	cmd.SetErr(&r.errOut)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("hub run did not stop")
		}
	})
	return cancel, done
}

func waitHello(t *testing.T, state string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if _, _, err := client.Connect(context.Background(), client.Options{Socket: filepath.Join(state, "hub.sock"), HelloTimeout: time.Second}); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the hub never answered")
}

func TestHubRunServesUntilItIsStopped(t *testing.T) {
	r := newHubRig(t)
	t.Setenv(paths.EnvConfigDir, t.TempDir())
	seen := withParts(t)
	cancel, done := startRun(t, r)
	waitHello(t, r.state)
	if len(*seen) != 1 || (*seen)[0].Concurrency != 6 {
		t.Errorf("the parts seam saw %+v, want one call with the default config", *seen)
	}
	cancel() // SIGTERM
	select {
	case err := <-done:
		done <- err // the cleanup waits for it too
		if err != nil {
			t.Fatalf("a stopped hub exits 0, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the hub did not stop")
	}
}

func TestASecondHubRunSaysSoAndExitsZero(t *testing.T) {
	r := newHubRig(t)
	t.Setenv(paths.EnvConfigDir, t.TempDir())
	withParts(t)
	startRun(t, r)
	waitHello(t, r.state)
	second := newHubRig(t)
	t.Setenv(paths.EnvStateDir, r.state) // the same state directory
	err := second.run("run")
	if err != nil {
		t.Fatalf("a second hub must exit 0, got %v", err)
	}
	if !strings.Contains(second.out.String()+second.errOut.String(), "already running (pid ") {
		t.Errorf("output %q / %q", second.out.String(), second.errOut.String())
	}
}

// The service manager starts a second hub again and again while a foreground one holds the lock. Its output goes to
// the log file, so the line is written at most once a minute there; a person at a terminal always sees it.
func TestARepeatedAlreadyRunningLineIsWrittenOncePerMinute(t *testing.T) {
	r := newHubRig(t)
	t.Setenv(paths.EnvConfigDir, t.TempDir())
	withParts(t)
	startRun(t, r)
	waitHello(t, r.state)
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	try := func() string {
		second := newHubRig(t)
		t.Setenv(paths.EnvStateDir, r.state)
		second.env.Now = func() time.Time { return now }
		if err := second.run("run"); err != nil {
			t.Fatal(err)
		}
		return second.out.String()
	}
	if got := try(); !strings.Contains(got, "already running") {
		t.Fatalf("the first time says so, got %q", got)
	}
	now = now.Add(30 * time.Second)
	if got := try(); got != "" {
		t.Errorf("30 s later it stays quiet, got %q", got)
	}
	now = now.Add(31 * time.Second)
	if got := try(); !strings.Contains(got, "already running") {
		t.Errorf("a minute later it says so again, got %q", got)
	}
}

// 0.4 ran on the defaults when it met a key it did not know. The hub must not start on a hub.yml it cannot read.
func TestHubRunRefusesAConfigWithAnUnknownKey(t *testing.T) {
	r := newHubRig(t)
	cfg := t.TempDir()
	t.Setenv(paths.EnvConfigDir, cfg)
	if err := os.WriteFile(filepath.Join(cfg, "hub.yml"), []byte("concurency: 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := withParts(t)
	err := r.run("run")
	if codeOf(err) != ExitUsage || !strings.Contains(err.Error(), "concurency") || !strings.Contains(err.Error(), "hub.yml") {
		t.Fatalf("got %v, want exit 2 naming the key and the file", err)
	}
	if len(*seen) != 0 {
		t.Error("the hub started its parts on a bad config")
	}
	if _, statErr := os.Stat(filepath.Join(r.state, "hub.sock")); statErr == nil {
		t.Error("the hub opened a socket on a bad config")
	}
}

func TestHubRunAppliesTheConfig(t *testing.T) {
	r := newHubRig(t)
	cfg := t.TempDir()
	t.Setenv(paths.EnvConfigDir, cfg)
	if err := os.WriteFile(filepath.Join(cfg, "hub.yml"), []byte("concurrency: 2\nkeep-running: true\nkeep-days: 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := withParts(t)
	startRun(t, r)
	waitHello(t, r.state)
	if len(*seen) != 1 || (*seen)[0].Concurrency != 2 || !(*seen)[0].KeepRunning || (*seen)[0].KeepDays != 3 {
		t.Errorf("the seam got %+v", *seen)
	}
}
