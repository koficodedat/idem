//go:build docker

package secrets

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
)

// A well-known fake AWS key shape gitleaks detects (not a real credential).
const fakeKey = "aws_access_key_id = AKIAZ7QXRT2BF4HJ6KLM\naws_secret_access_key = 9fJk2LmNoPqRsTuVwXyZaBcDeFgHiJkLmNoPqRsT\n"

func gitC(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func repo(t *testing.T) (dir, base, leak, clean string) {
	dir = t.TempDir()
	gitC(t, dir, "init", "-q", "-b", "main")
	gitC(t, dir, "config", "user.email", "t@example.com")
	gitC(t, dir, "config", "user.name", "t")
	gitC(t, dir, "config", "commit.gpgsign", "false")
	write := func(name, data string) { os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644) }
	write("a", "a\n")
	gitC(t, dir, "add", "-A")
	gitC(t, dir, "commit", "-q", "-m", "base")
	base = gitC(t, dir, "rev-parse", "HEAD")
	write("creds.ini", fakeKey)
	gitC(t, dir, "add", "-A")
	gitC(t, dir, "commit", "-q", "-m", "leak")
	leak = gitC(t, dir, "rev-parse", "HEAD")
	write("b", "b\n")
	gitC(t, dir, "add", "-A")
	gitC(t, dir, "commit", "-q", "-m", "clean")
	clean = gitC(t, dir, "rev-parse", "HEAD")
	return
}

func scan(t *testing.T, dir, sha string, ranges ...string) (int, string) {
	t.Helper()
	r, err := git.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	code, err := Scan{Docker: &docker.CLI{}, Repo: r, Sha: sha, Ranges: ranges, Name: "idem-secrets-test"}.Run(context.Background(), &log)
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	return code, log.String()
}

func TestLeakInRangeFails(t *testing.T) {
	dir, base, _, clean := repo(t)
	code, log := scan(t, dir, clean, base+".."+clean)
	if code == 0 || !strings.Contains(log, "leaks found: ") || strings.Contains(log, "leaks found: 0") {
		t.Fatalf("exit %d: want gitleaks to report the leak itself:\n%s", code, log)
	}
	if strings.Contains(log, "9fJk2LmNoPqRsTuV") {
		t.Error("secret printed unredacted")
	}
}

func TestLeakOutsideRangePasses(t *testing.T) {
	dir, _, leak, clean := repo(t)
	code, log := scan(t, dir, clean, leak+".."+clean)
	if code != 0 || !strings.Contains(log, "no leaks found") {
		t.Fatalf("exit %d for a range without the leak:\n%s", code, log)
	}
}

func TestFromLinkedWorktree(t *testing.T) {
	dir, base, _, clean := repo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	gitC(t, dir, "worktree", "add", "-q", wt)
	if code, log := scan(t, wt, clean, base+".."+clean); code == 0 || !strings.Contains(log, "leaks found: ") {
		t.Fatalf("exit %d: leak not found from a worktree:\n%s", code, log)
	}
}

func TestUnknownBaseIsAnError(t *testing.T) {
	dir, _, _, clean := repo(t)
	r, _ := git.Open(dir)
	_, err := Scan{Docker: &docker.CLI{}, Repo: r, Sha: clean, Ranges: []string{"origin/main.." + clean}, Name: "idem-secrets-test"}.Run(context.Background(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "does not resolve") {
		t.Fatalf("err = %v", err)
	}
}

func TestPathWithSpacesAndReplaceRefs(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "my project")
	os.MkdirAll(parent, 0o755)
	dir, base, leak, clean := repo(t)
	moved := filepath.Join(parent, "repo")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	// A clean local replacement for the leaking commit must not hide it.
	tree := gitC(t, moved, "rev-parse", base+"^{tree}")
	fake := gitC(t, moved, "commit-tree", tree, "-p", base, "-m", "replacement")
	gitC(t, moved, "replace", leak, fake)
	code, log := scan(t, moved, clean, base+".."+clean)
	if code == 0 || !strings.Contains(log, "leaks found: ") {
		t.Fatalf("exit %d with a spaced path and a replace ref:\n%s", code, log)
	}
}
