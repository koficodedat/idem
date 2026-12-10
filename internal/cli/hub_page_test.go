package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
	"github.com/koficodedat/idem/internal/hub/paths"
)

const pageToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// hubYML points IDEM_CONFIG_DIR at a directory with this hub.yml.
func hubYML(t *testing.T, text string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hub.yml"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(paths.EnvConfigDir, dir)
}

func writeToken(t *testing.T, r *cmdRig, text string) {
	t.Helper()
	if err := os.WriteFile(paths.PageToken(r.hub.Dir), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The address comes from the hub that runs (hello), not from hub.yml: a hub.yml that says something else, as when the
// hub has not been restarted since it changed, does not matter.
func TestQueueURLPrintsTheAddressTheHubSays(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{PageURL: "http://127.0.0.1:7800"})
	t.Setenv(paths.EnvConfigDir, t.TempDir()) // no hub.yml: the defaults say 7717
	code, out, errOut := r.run("queue", "--url")
	if code != 0 || strings.TrimSpace(out) != "http://127.0.0.1:7800/" {
		t.Errorf("exit %d: %q %q", code, out, errOut)
	}
}

// With a token the link carries the one in the state directory, for the owner to open; nothing else prints it.
func TestQueueURLCarriesTheTokenWhenThePageAsksForOne(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{PageURL: "http://127.0.0.1:7717", PageToken: true})
	if code, _, errOut := r.run("queue", "--url"); code != 2 || !strings.Contains(errOut, "token") {
		t.Errorf("no token file yet: exit %d %q", code, errOut)
	}
	writeToken(t, r, pageToken+"\n")
	code, out, _ := r.run("queue", "--url")
	if code != 0 || strings.TrimSpace(out) != "http://127.0.0.1:7717/?t="+pageToken {
		t.Errorf("exit %d: %q", code, out)
	}
	if _, out, _ := r.run("queue"); strings.Contains(out, pageToken) {
		t.Error("idem queue printed the token")
	}
}

// A token file left by an earlier hub is not used when this hub has a page that asks for none.
func TestAStaleTokenFileIsNotUsedWhenThePageAsksForNone(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{PageURL: "http://127.0.0.1:7717"})
	writeToken(t, r, pageToken)
	if _, out, _ := r.run("queue", "--url"); strings.Contains(out, "t=") {
		t.Errorf("the link has a token: %q", out)
	}
}

// A page that is not bound says nothing, whatever hub.yml says.
func TestQueueURLSaysWhenThePageIsOff(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	hubYML(t, "page: true\n")
	if code, out, errOut := r.run("queue", "--url"); code != 2 || out != "" || !strings.Contains(errOut, "not running") {
		t.Errorf("exit %d %q %q", code, out, errOut)
	}
}

func TestWatchPrintsTheRunPageLink(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{PageURL: "http://127.0.0.1:7717", PageToken: true})
	writeToken(t, r, pageToken)
	r.run("submit", "--branch", "feature-x")
	id := r.hub.Runs()[0].ID
	waitFor10s(t, func() bool { return r.hub.Runs()[0].Outcome == api.OutcomePass })
	_, out, _ := r.run("watch", id)
	mustContain(t, out, "idem: run page: http://127.0.0.1:7717/r/"+id+"?t="+pageToken)
}

func TestWatchSaysNothingAboutAPageThatIsOff(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	hubYML(t, "page: true\n")
	r.run("submit", "--branch", "feature-x")
	waitFor10s(t, func() bool { return r.hub.Runs()[0].Outcome == api.OutcomePass })
	_, out, _ := r.run("watch", r.hub.Runs()[0].ID)
	if strings.Contains(out, "run page") {
		t.Errorf("a page that is off was mentioned:\n%s", out)
	}
}
