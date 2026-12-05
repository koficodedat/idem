// Package git wraps the git CLI for the few things idem needs.
package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Repo is a checkout: Dir is its top level, CommonDir the git dir shared by all worktrees, GitDir this
// worktree's own git dir (equal to CommonDir in the main worktree).
type Repo struct {
	Dir, CommonDir, GitDir string
}

// envDrop are variables git exports to hooks (or a user may set) that would point git at another repository.
var envDrop = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX", "GIT_REPLACE_REF_BASE",
	"GIT_NO_REPLACE_OBJECTS",
}

// cleanEnv is the process environment without envDrop.
func cleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, d := range envDrop {
			if k == d {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	// refs/replace/* must not change what a commit's tree is (design §4.3: the workspace is exactly the tree).
	return append(out, "GIT_NO_REPLACE_OBJECTS=1")
}

// Open finds the repository containing dir. Inherited GIT_DIR and friends are ignored.
func Open(dir string) (*Repo, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	out, err := run(abs, nil, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 3 {
		return nil, fmt.Errorf("git rev-parse: unexpected output %q", out)
	}
	return &Repo{Dir: lines[0], CommonDir: lines[1], GitDir: lines[2]}, nil
}

func run(dir string, stdin []byte, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return output(cmd, args)
}

// output runs cmd with the cleaned environment and returns trimmed stdout, or an error with git's stderr.
func output(cmd *exec.Cmd, args []string) (string, error) {
	cmd.Env = cleanEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimRight(stdout.String(), "\n"), nil
}

// Command returns an exec.Cmd for git in this checkout, with the cleaned environment.
func (r *Repo) Command(args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", r.Dir}, args...)...)
	cmd.Env = cleanEnv()
	return cmd
}

// Run runs git in the checkout and returns trimmed stdout.
func (r *Repo) Run(args ...string) (string, error) { return run(r.Dir, nil, args...) }

// waitDelay bounds how long RunContext waits, once git is killed, for a helper it started (ssh, a remote helper)
// that still holds its output open.
const waitDelay = 2 * time.Second

// RunContext is Run that stops git when ctx ends. The error then names the context's cause.
func (r *Repo) RunContext(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", r.Dir}, args...)...)
	cmd.WaitDelay = waitDelay
	out, err := output(cmd, args)
	if err != nil && ctx.Err() != nil {
		return "", fmt.Errorf("git %s: stopped: %w", strings.Join(args, " "), context.Cause(ctx))
	}
	return out, err
}

// Head is the checked-out commit.
func (r *Repo) Head() (string, error) { return r.Run("rev-parse", "HEAD") }

// Tree is the tree of a commit.
func (r *Repo) Tree(sha string) (string, error) { return r.Run("rev-parse", sha+"^{tree}") }

// HasCommit reports whether the commit exists in this clone.
func (r *Repo) HasCommit(sha string) bool {
	_, err := r.Run("cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// Dirty counts uncommitted and untracked paths.
func (r *Repo) Dirty() (int, error) {
	out, err := r.Run("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return 0, err
	}
	if out == "" {
		return 0, nil
	}
	return len(strings.Split(out, "\n")), nil
}

var githubURL = regexp.MustCompile(`^(?:git@github\.com:|ssh://git@github\.com/|https://(?:[^@/]+@)?github\.com/)([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

// ParseGitHubURL returns owner and name for a github.com remote URL (ssh or https).
func ParseGitHubURL(url string) (owner, name string, ok bool) {
	m := githubURL.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// RemoteRepo resolves a named remote to its GitHub owner and name.
func (r *Repo) RemoteRepo(remote string) (owner, name string, ok bool) {
	// The URL as configured, not `remote get-url` (which applies url.<base>.insteadOf rewrites). A remote may
	// list several URLs; git fetches from the first, so that one decides (an empty value resets the list).
	all, err := r.Run("config", "--get-all", "remote."+remote+".url")
	if err != nil {
		return "", "", false
	}
	first := ""
	for _, u := range strings.Split(all, "\n") {
		if u == "" {
			first = ""
			continue
		}
		if first == "" {
			first = u
		}
	}
	return ParseGitHubURL(first)
}
