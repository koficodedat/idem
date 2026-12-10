package hubrig

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const digest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

// ValidConfig is a .idem.yml that parses.
const ValidConfig = "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  index: " + digest + "\n  platforms: {linux/arm64: " + digest +
	"}\njobs: {a: {steps: [{run: 'true'}]}}\n"

// Repo is a scratch git repository with one commit on main.
type Repo struct {
	t      testing.TB
	Dir    string // the checkout, symlinks resolved
	Common string // its git common dir
}

// NewRepo makes a repo holding files (path to content) and a GitHub-looking origin. Global and system git config are
// switched off for the test, so nothing on the machine changes what git does.
func NewRepo(t testing.TB, files map[string]string) *Repo {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &Repo{t: t, Dir: dir, Common: filepath.Join(dir, ".git")}
	r.Git("init", "-q", "-b", "main")
	r.Git("config", "user.email", "alpha@example.com")
	r.Git("config", "user.name", "alpha")
	r.Git("config", "commit.gpgsign", "false")
	r.Git("remote", "add", "origin", "https://github.com/acme/alpha.git")
	for p, c := range files {
		r.write(p, c)
	}
	r.Git("add", "-A")
	r.Git("commit", "-q", "--allow-empty", "-m", "init")
	return r
}

// Git runs git in the checkout and returns trimmed output. It fails the test on an error.
func (r *Repo) Git(args ...string) string {
	r.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", r.Dir}, args...)...).CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *Repo) write(path, content string) {
	r.t.Helper()
	full := filepath.Join(r.Dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// Commit writes the files, commits them and returns the new sha.
func (r *Repo) Commit(files map[string]string) string {
	r.t.Helper()
	for p, c := range files {
		r.write(p, c)
	}
	r.Git("add", "-A")
	r.Git("commit", "-q", "-m", "change")
	return r.Head()
}

// Head is the checked-out commit.
func (r *Repo) Head() string { return r.Git("rev-parse", "HEAD") }

// Register does what `idem hub add` does: sets idem.hub true in the repo's own config.
func (r *Repo) Register() {
	r.t.Helper()
	r.Git("config", "--file", filepath.Join(r.Common, "config"), "idem.hub", "true")
}

// RunsDir is the directory the hub makes for a sha, and the committed hook scripts look for.
func (r *Repo) RunsDir(sha string) string { return filepath.Join(r.Common, "idem", "runs", sha) }
