package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var (
	releaseOnce sync.Once
	releaseBin  string
	releaseErr  error
)

// releaseIdem builds idem stamped as release 0.4.0: a development build passes every `idem:` minimum.
func releaseIdem(t *testing.T) string {
	t.Helper()
	releaseOnce.Do(func() {
		releaseBin = filepath.Join(filepath.Dir(idemBin), "release", "idem")
		out, err := exec.Command("go", "build", "-o", releaseBin, "-ldflags",
			"-X github.com/koficodedat/idem/internal/version.Version=0.4.0", "../../cmd/idem").CombinedOutput()
		if err != nil {
			releaseErr = err
			t.Logf("%s", out)
		}
	})
	if releaseErr != nil {
		t.Fatal(releaseErr)
	}
	return releaseBin
}

// A config that needs a newer idem may use keys this idem does not know. idem reads `idem:` before the strict
// decode, so the person is told to upgrade, not that a key is not found (design §5).
func TestNewerConfigAsksForTheUpgrade(t *testing.T) {
	bin := releaseIdem(t)
	for _, c := range []struct {
		name, min, want, not string
	}{
		{"needs a newer idem", "99.0.0", "needs idem 99.0.0 or newer, this is 0.4.0. Upgrade: brew upgrade", "not found"},
		{"minimum met", "0.4.0", "field later not found", "Upgrade"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := setupEnv(t, nil, true)
			cfg := "version: 1\nidem: " + c.min + "\nimage:\n  ref: ghcr.io/o/r-ci\n  index: " + fakeDigest +
				"\n  platforms: {linux/arm64: " + fakeDigest + "}\njobs: {a: {later: true, steps: [{run: 'true'}]}}\n"
			if err := os.WriteFile(filepath.Join(e.work, ".idem.yml"), []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}
			e.mustGit("add", ".idem.yml")
			e.mustGit("commit", "-q", "-m", "a newer key")
			cmd := exec.Command(bin, "run", "--native")
			cmd.Dir, cmd.Env = e.work, append(os.Environ(), append(e.vars, "XDG_CONFIG_HOME="+t.TempDir())...)
			out, err := cmd.CombinedOutput()
			code := 0
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != 2 || !strings.Contains(string(out), c.want) || strings.Contains(string(out), c.not) {
				t.Errorf("exit %d, output:\n%s\nwant exit 2 with %q and no %q", code, out, c.want, c.not)
			}
		})
	}
}
