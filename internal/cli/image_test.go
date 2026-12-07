package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/version"
)

// Commands that read .idem.yml from the working tree read `idem:` before the strict decode too, so a config written
// for a newer idem asks for the upgrade, not for an unknown key (design §5).
func TestImageInputsAsksForTheUpgrade(t *testing.T) {
	old := version.Version
	version.Version = "0.4.0"
	defer func() { version.Version = old }()
	dir := t.TempDir()
	cfg := "version: 1\nidem: 99.0.0\nimage: {ref: ghcr.io/o/r-ci}\njobs: {a: {later: true, steps: [{run: x}]}}\n"
	if err := os.WriteFile(filepath.Join(dir, ".idem.yml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := Execute([]string{"image", "inputs", "-C", dir}, &out, &errOut)
	if msg := errOut.String(); code != ExitUsage || !strings.Contains(msg, "needs idem 99.0.0 or newer, this is 0.4.0") || strings.Contains(msg, "not found") {
		t.Errorf("exit %d, stderr %q: want the upgrade, not the unknown key", code, msg)
	}
}
