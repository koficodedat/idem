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

func TestQueueURLPrintsThePageAddress(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	hubYML(t, "page-port: 7800\n")
	code, out, errOut := r.run("queue", "--url")
	if code != 0 || strings.TrimSpace(out) != "http://127.0.0.1:7800/" {
		t.Errorf("exit %d: %q %q", code, out, errOut)
	}
}

// With page-token the link carries the token from the state directory, for the owner to open; nothing else does.
func TestQueueURLCarriesTheTokenWhenThePageAsksForOne(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	hubYML(t, "page-token: true\n")
	if code, _, errOut := r.run("queue", "--url"); code != 2 || !strings.Contains(errOut, "token") {
		t.Errorf("no token file yet: exit %d %q", code, errOut)
	}
	if err := os.WriteFile(paths.PageToken(r.hub.Dir), []byte(pageToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := r.run("queue", "--url")
	if code != 0 || strings.TrimSpace(out) != "http://127.0.0.1:7717/?t="+pageToken {
		t.Errorf("exit %d: %q", code, out)
	}
	// The ordinary queue text does not print the token.
	if _, out, _ := r.run("queue"); strings.Contains(out, pageToken) {
		t.Error("idem queue printed the token")
	}
}

func TestQueueURLSaysWhenThePageIsOff(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	hubYML(t, "page: false\n")
	if code, _, errOut := r.run("queue", "--url"); code != 2 || !strings.Contains(errOut, "page: false") {
		t.Errorf("exit %d %q", code, errOut)
	}
}

func TestWatchPrintsTheRunPageLink(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	hubYML(t, "page-token: true\n")
	if err := os.WriteFile(paths.PageToken(r.hub.Dir), []byte(pageToken), 0o600); err != nil {
		t.Fatal(err)
	}
	r.run("submit", "--branch", "feature-x")
	id := r.hub.Runs()[0].ID
	waitFor10s(t, func() bool { return r.hub.Runs()[0].Outcome == api.OutcomePass })
	_, out, _ := r.run("watch", id)
	mustContain(t, out, "idem: run page: http://127.0.0.1:7717/r/"+id+"?t="+pageToken)
}

func TestWatchSaysNothingAboutAPageThatIsOff(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	hubYML(t, "page: false\n")
	r.run("submit", "--branch", "feature-x")
	waitFor10s(t, func() bool { return r.hub.Runs()[0].Outcome == api.OutcomePass })
	_, out, _ := r.run("watch", r.hub.Runs()[0].ID)
	if strings.Contains(out, "run page") {
		t.Errorf("a page that is off was mentioned:\n%s", out)
	}
}
