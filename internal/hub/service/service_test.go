package service

import (
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fileOpts() FileOptions {
	return FileOptions{Binary: "/opt/homebrew/bin/idem", LogPath: "/Users/alpha/.local/state/idem/hub/hub.log"}
}

func TestPlistMatchesTheGolden(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "dev.idem.hub.plist"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Plist(fileOpts())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("plist differs from testdata/dev.idem.hub.plist:\n%s", got)
	}
}

func TestPlistIsWellFormedXMLAndEscapesPaths(t *testing.T) {
	o := fileOpts()
	o.Binary = "/Users/a&b/<bin>/idem"
	got, err := Plist(o)
	if err != nil {
		t.Fatal(err)
	}
	dec := xml.NewDecoder(strings.NewReader(string(got)))
	for {
		if _, err := dec.Token(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("not well-formed: %v\n%s", err, got)
		}
	}
	if !strings.Contains(string(got), "/Users/a&amp;b/&lt;bin&gt;/idem") {
		t.Errorf("the binary path was not escaped:\n%s", got)
	}
}

func TestPlistPassesThePlatformLinterWhenThereIsOne(t *testing.T) {
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		t.Skip("plutil is not on this system") // macOS has it; the golden test covers the content everywhere
	}
	p := filepath.Join(t.TempDir(), "x.plist")
	b, _ := Plist(fileOpts())
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(plutil, "-lint", p).CombinedOutput(); err != nil {
		t.Fatalf("plutil: %v\n%s", err, out)
	}
}

func TestPlistForwardsAStateDirOverride(t *testing.T) {
	o := fileOpts()
	o.StateDir = "/scratch/hub"
	got, _ := Plist(o)
	mustContain(t, string(got), "<key>IDEM_STATE_DIR</key>", "<string>/scratch/hub</string>")
}

func TestPlistNeedsAnAbsoluteBinary(t *testing.T) {
	o := fileOpts()
	o.Binary = "idem"
	if _, err := Plist(o); err == nil {
		t.Fatal("launchd needs an absolute program path")
	}
}

func TestSystemdUnitContent(t *testing.T) {
	got, err := SystemdUnit(FileOptions{Binary: "/home/alpha/bin/idem", LogPath: "/home/alpha/.local/state/idem/hub/hub.log"})
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, string(got),
		"[Unit]", "[Service]", "[Install]",
		"ExecStart=/home/alpha/bin/idem hub run\n",
		"Restart=always\n",
		"Environment=PATH=/usr/local/bin:/usr/bin:/bin\n",
		"StandardOutput=append:/home/alpha/.local/state/idem/hub/hub.log\n",
		"StandardError=append:/home/alpha/.local/state/idem/hub/hub.log\n",
		"WantedBy=default.target\n")
}

func TestSystemdUnitQuotesAPathWithSpaces(t *testing.T) {
	got, _ := SystemdUnit(FileOptions{Binary: "/home/a b/idem", LogPath: "/l"})
	mustContain(t, string(got), `ExecStart="/home/a b/idem" hub run`)
}

func TestSystemdUnitForwardsAStateDirOverride(t *testing.T) {
	got, _ := SystemdUnit(FileOptions{Binary: "/b/idem", LogPath: "/l", StateDir: "/scratch/hub", ConfigDir: "/scratch/cfg"})
	mustContain(t, string(got), `Environment="IDEM_STATE_DIR=/scratch/hub"`+"\n", `Environment="IDEM_CONFIG_DIR=/scratch/cfg"`+"\n")
}

// systemd reads % as a specifier and $ as a variable in ExecStart, and splits an Environment line at spaces unless the
// whole assignment is quoted.
func TestSystemdUnitEscapesSpecialCharactersInPaths(t *testing.T) {
	got, _ := SystemdUnit(FileOptions{Binary: "/home/a%u/b$HOME/idem", LogPath: "/l", StateDir: "/scratch/my hub"})
	mustContain(t, string(got), "ExecStart=/home/a%%u/b$$HOME/idem hub run\n", `Environment="IDEM_STATE_DIR=/scratch/my hub"`+"\n")
}

func TestPlistForwardsAConfigDirOverride(t *testing.T) {
	o := fileOpts()
	o.ConfigDir = "/scratch/cfg"
	got, _ := Plist(o)
	mustContain(t, string(got), "<key>IDEM_CONFIG_DIR</key>", "<string>/scratch/cfg</string>")
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/Users/alpha/Library/x.plist": "/Users/alpha/Library/x.plist",
		"/Users/a b/x.plist":           "'/Users/a b/x.plist'",
		"/Users/o'neil/x.plist":        `'/Users/o'\''neil/x.plist'`,
		"/Users/$HOME/x":               "'/Users/$HOME/x'",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadHintQuotesAPathWithSpaces(t *testing.T) {
	mac := Platform{GOOS: "darwin", Home: "/Users/a b", UID: 501}
	want := "launchctl bootstrap gui/$(id -u) '/Users/a b/Library/LaunchAgents/dev.idem.hub.plist'"
	if got := mac.LoadHint(); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestRefuseTempBinaries(t *testing.T) {
	tmp := "/var/folders/ab/cd/T"
	for _, p := range []string{
		"/var/folders/ab/cd/T/go-build123/b001/exe/idem",
		"/var/folders/ab/cd/T/idem",
		"/tmp/idem",
		"/private/tmp/x/idem",
		"/Users/alpha/.cache/go-build/ab/idem",
		"/work/go-build9/b001/exe/idem",
	} {
		if err := RefuseTemp(p, tmp); err == nil {
			t.Errorf("%s: a temp or go-build binary must be refused", p)
		}
	}
	for _, p := range []string{"/opt/homebrew/bin/idem", "/usr/local/bin/idem", "/Users/alpha/go/bin/idem", "/home/alpha/bin/idem"} {
		if err := RefuseTemp(p, tmp); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestRefuseTempExplainsTheWayOut(t *testing.T) {
	err := RefuseTemp("/tmp/idem", "/tmp")
	mustContain(t, err.Error(), "--binary")
}

// brew upgrade moves the Cellar directory but keeps the symlink in bin, so the service file must name the symlink.
func TestStableBinaryPrefersTheHomebrewSymlink(t *testing.T) {
	root := t.TempDir()
	cellar := filepath.Join(root, "Cellar", "idem", "0.5.0", "bin")
	if err := os.MkdirAll(cellar, 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(cellar, "idem")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "bin", "idem")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	resolvedRoot, _ := filepath.EvalSymlinks(root)
	want := filepath.Join(resolvedRoot, "bin", "idem")
	for _, exe := range []string{real, link} {
		got, err := StableBinary(exe, filepath.EvalSymlinks)
		if err != nil || got != want {
			t.Errorf("StableBinary(%s) = %q, %v; want %q", exe, got, err, want)
		}
	}
}

// idem ships as a cask: <prefix>/Caskroom/idem/<version>/idem, linked at <prefix>/bin/idem.
func TestStableBinaryPrefersTheCaskSymlink(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "Caskroom", "idem", "0.5.0", "idem")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "bin", "idem")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	resolvedRoot, _ := filepath.EvalSymlinks(root)
	want := filepath.Join(resolvedRoot, "bin", "idem")
	for _, exe := range []string{real, link} {
		got, err := StableBinary(exe, filepath.EvalSymlinks)
		if err != nil || got != want {
			t.Errorf("StableBinary(%s) = %q, %v; want %q", exe, got, err, want)
		}
	}
}

func TestStableBinaryKeepsAnOrdinaryPath(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "idem")
	if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := StableBinary(exe, filepath.EvalSymlinks)
	want, _ := filepath.EvalSymlinks(exe)
	if err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
}

func TestStableBinaryWhenTheBrewLinkPointsElsewhere(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "Cellar", "idem", "0.5.0", "bin", "idem")
	other := filepath.Join(root, "other", "idem")
	for _, p := range []string{real, other} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(root, "bin", "idem")); err != nil {
		t.Fatal(err)
	}
	got, err := StableBinary(real, filepath.EvalSymlinks)
	wantReal, _ := filepath.EvalSymlinks(real)
	if err != nil || got != wantReal {
		t.Errorf("got %q, %v; want the resolved binary %q", got, err, wantReal)
	}
}

func TestStableBinaryOfAMissingFileIsAnError(t *testing.T) {
	if _, err := StableBinary(filepath.Join(t.TempDir(), "gone"), filepath.EvalSymlinks); err == nil {
		t.Fatal("want an error")
	}
}

func TestPlatformCommands(t *testing.T) {
	mac := Platform{GOOS: "darwin", Home: "/Users/alpha", UID: 501}
	eq := func(name string, got, want []string) {
		t.Helper()
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	eq("start", mac.StartCmd(), []string{"launchctl", "kickstart", "gui/501/dev.idem.hub"})
	eq("restart now", mac.RestartNowCmd(), []string{"launchctl", "kickstart", "-k", "gui/501/dev.idem.hub"})
	eq("signal", mac.TermCmd(), []string{"launchctl", "kill", "SIGTERM", "gui/501/dev.idem.hub"})
	if got := mac.FilePath(); got != "/Users/alpha/Library/LaunchAgents/dev.idem.hub.plist" {
		t.Errorf("file: %s", got)
	}
	lin := Platform{GOOS: "linux", Home: "/home/alpha", UID: 1000}
	eq("linux start", lin.StartCmd(), []string{"systemctl", "--user", "start", "idem-hub.service"})
	eq("linux term", lin.TermCmd(), []string{"systemctl", "--user", "kill", "--signal=SIGTERM", "idem-hub.service"})
	eq("linux restart now", lin.RestartNowCmd(), []string{"systemctl", "--user", "restart", "idem-hub.service"})
	if got := lin.FilePath(); got != "/home/alpha/.config/systemd/user/idem-hub.service" {
		t.Errorf("linux file: %s", got)
	}
}

func TestPlatformHintsAreTheCommandsTheOwnerRuns(t *testing.T) {
	mac := Platform{GOOS: "darwin", Home: "/Users/alpha", UID: 501}
	if got := mac.LoadHint(); got != "launchctl bootstrap gui/$(id -u) /Users/alpha/Library/LaunchAgents/dev.idem.hub.plist" {
		t.Errorf("load hint: %s", got)
	}
	if got := mac.UnloadHint(); got != "launchctl bootout gui/$(id -u)/dev.idem.hub" {
		t.Errorf("unload hint: %s", got)
	}
	lin := Platform{GOOS: "linux", Home: "/home/alpha"}
	if got := lin.LoadHint(); got != "systemctl --user enable --now idem-hub.service" {
		t.Errorf("linux load hint: %s", got)
	}
	if got := lin.UnloadHint(); got != "systemctl --user disable --now idem-hub.service" {
		t.Errorf("linux unload hint: %s", got)
	}
}

func TestUnsupportedPlatform(t *testing.T) {
	if _, err := (Platform{GOOS: "plan9"}).Render(fileOpts()); err == nil {
		t.Fatal("only macOS and Linux are supported")
	}
}

func TestInstallWritesTheFileAndNothingElse(t *testing.T) {
	home := t.TempDir()
	p := Platform{GOOS: "darwin", Home: home, UID: 501}
	path, err := Install(p, fileOpts())
	if err != nil {
		t.Fatal(err)
	}
	if path != p.FilePath() {
		t.Errorf("path %s", path)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("stat: %v %v", err, st)
	}
	b, _ := os.ReadFile(path)
	want, _ := Plist(fileOpts())
	if string(b) != string(want) {
		t.Error("file content differs from Plist")
	}
}

func TestInstallReplacesAnOlderFile(t *testing.T) {
	home := t.TempDir()
	p := Platform{GOOS: "darwin", Home: home, UID: 501}
	if _, err := Install(p, fileOpts()); err != nil {
		t.Fatal(err)
	}
	o := fileOpts()
	o.Binary = "/usr/local/bin/idem"
	if _, err := Install(p, o); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p.FilePath())
	mustContain(t, string(b), "/usr/local/bin/idem")
}

func TestRemoveFile(t *testing.T) {
	home := t.TempDir()
	p := Platform{GOOS: "darwin", Home: home}
	if err := RemoveFile(p); err != nil {
		t.Fatalf("removing a file that is not there is not an error: %v", err)
	}
	if _, err := Install(p, fileOpts()); err != nil {
		t.Fatal(err)
	}
	if err := RemoveFile(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.FilePath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file still there: %v", err)
	}
}

func mustContain(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("%q does not contain %q", s, p)
		}
	}
}
