package git

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// newRepo makes a repo with one commit of the given files (path → content; a "->" prefix makes a symlink).
func newRepo(t *testing.T, files map[string]string, exec755 ...string) (*Repo, string) {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q", "-b", "main")
	mustGit(t, dir, "config", "user.email", "t@example.com")
	mustGit(t, dir, "config", "user.name", "t")
	mustGit(t, dir, "config", "commit.gpgsign", "false")
	for p, c := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if target, ok := strings.CutPrefix(c, "->"); ok {
			if err := os.Symlink(target, full); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range exec755 {
		if err := os.Chmod(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "commit", "-q", "-m", "init")
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	head, err := r.Head()
	if err != nil {
		t.Fatal(err)
	}
	return r, head
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = cleanEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type tarFile struct {
	mode     int64
	typ      byte
	content  string
	linkname string
}

func readTar(t *testing.T, data []byte) map[string]tarFile {
	t.Helper()
	files := map[string]tarFile{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		files[h.Name] = tarFile{mode: h.Mode, typ: h.Typeflag, content: string(b), linkname: h.Linkname}
	}
}

func TestWriteTreeTarIsExactlyTheTree(t *testing.T) {
	r, head := newRepo(t, map[string]string{
		".gitattributes":      "tests/** export-ignore\nversion.txt export-subst\n",
		"tests/a_test.js":     "test\n",
		"version.txt":         "$Format:%H$\n",
		"bin/run.sh":          "#!/bin/sh\n",
		"link":                "->version.txt",
		"dir with space/ü.md": "unicode\n",
	}, "bin/run.sh")
	var buf bytes.Buffer
	if err := r.WriteTreeTar(head, &buf); err != nil {
		t.Fatal(err)
	}
	files := readTar(t, buf.Bytes())
	if f, ok := files["tests/a_test.js"]; !ok || f.content != "test\n" {
		t.Errorf("export-ignore file missing or wrong: %+v", f)
	}
	if got := files["version.txt"].content; got != "$Format:%H$\n" {
		t.Errorf("export-subst applied: %q", got)
	}
	if got := files["bin/run.sh"].mode; got != 0o755 {
		t.Errorf("executable mode = %o", got)
	}
	if got := files[".gitattributes"].mode; got != 0o644 {
		t.Errorf("regular mode = %o", got)
	}
	if f := files["link"]; f.typ != tar.TypeSymlink || f.linkname != "version.txt" {
		t.Errorf("symlink = %+v", f)
	}
	if got := files["dir with space/ü.md"].content; got != "unicode\n" {
		t.Errorf("unicode path content = %q", got)
	}
	if f, ok := files["dir with space/"]; !ok || f.typ != tar.TypeDir {
		t.Error("parent directory entry missing")
	}

	var again bytes.Buffer
	if err := r.WriteTreeTar(head, &again); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), again.Bytes()) {
		t.Error("same tree gave different tar bytes")
	}
}

func TestWriteTreeTarRefusesSubmodules(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"a": "a"})
	sub, _ := newRepo(t, map[string]string{"b": "b"})
	mustGit(t, r.Dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub.Dir, "sub")
	mustGit(t, r.Dir, "commit", "-q", "-m", "sub")
	head, _ := r.Head()
	err := r.WriteTreeTar(head, io.Discard)
	if !errors.Is(err, ErrSubmodule) {
		t.Fatalf("err = %v, want ErrSubmodule", err)
	}
}

func TestOpenFromLinkedWorktreeFindsCommonDir(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"a": "a"})
	wt := filepath.Join(t.TempDir(), "wt")
	mustGit(t, r.Dir, "worktree", "add", "-q", wt)
	w, err := Open(wt)
	if err != nil {
		t.Fatal(err)
	}
	if w.CommonDir != r.CommonDir {
		t.Errorf("CommonDir = %s, want %s", w.CommonDir, r.CommonDir)
	}
	if w.GitDir == r.GitDir {
		t.Error("linked worktree should have its own GitDir")
	}
	wantDir, _ := filepath.EvalSymlinks(wt)
	if gotDir, _ := filepath.EvalSymlinks(w.Dir); gotDir != wantDir {
		t.Errorf("Dir = %s, want %s", gotDir, wantDir)
	}
}

func TestOpenIgnoresInheritedGitDir(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"a": "a"})
	other, _ := newRepo(t, map[string]string{"b": "b"})
	t.Setenv("GIT_DIR", other.GitDir)
	t.Setenv("GIT_WORK_TREE", other.Dir)
	got, err := Open(r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.CommonDir != r.CommonDir {
		t.Errorf("CommonDir = %s, want %s (GIT_DIR leaked)", got.CommonDir, r.CommonDir)
	}
}

func TestDirty(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"a": "a"})
	if n, err := r.Dirty(); err != nil || n != 0 {
		t.Fatalf("clean repo: %d, %v", n, err)
	}
	os.WriteFile(filepath.Join(r.Dir, "a"), []byte("changed"), 0o644)
	os.WriteFile(filepath.Join(r.Dir, "new"), []byte("x"), 0o644)
	if n, _ := r.Dirty(); n != 2 {
		t.Errorf("dirty = %d, want 2", n)
	}
}

func TestParseGitHubURL(t *testing.T) {
	for url, want := range map[string]string{
		"git@github.com:koficodedat/beta.git":       "koficodedat/beta",
		"https://github.com/koficodedat/beta":       "koficodedat/beta",
		"https://github.com/koficodedat/beta.git":   "koficodedat/beta",
		"https://x-access-token@github.com/o/r.git": "o/r",
		"ssh://git@github.com/o/my.repo.git":        "o/my.repo",
		"https://gitlab.com/o/r.git":                "",
		"git@github.com.evil.com:o/r.git":           "",
		"https://github.com/o/r/extra":              "",
	} {
		o, n, ok := ParseGitHubURL(url)
		got := ""
		if ok {
			got = o + "/" + n
		}
		if got != want {
			t.Errorf("ParseGitHubURL(%q) = %q, want %q", url, got, want)
		}
	}
}

// craftedTree commits a tree built with mktree (paths git checkout would refuse).
func craftedTree(t *testing.T, r *Repo, entries string) string {
	t.Helper()
	blob := strings.TrimSpace(gitIn(t, r.Dir, "x\n", "hash-object", "-w", "--stdin"))
	tree := strings.TrimSpace(gitIn(t, r.Dir, strings.ReplaceAll(entries, "BLOB", blob), "mktree", "--missing"))
	return strings.TrimSpace(mustGit(t, r.Dir, "commit-tree", tree, "-m", "crafted"))
}

func gitIn(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = cleanEnv()
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestWriteTreeTarRefusesUnsafePaths(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"a": "a"})
	for name, entries := range map[string]string{
		"dotgit":       "100644 blob BLOB\t.git\n",
		"dotgit upper": "100644 blob BLOB\t.GIT\n",
		"dotdot":       "100644 blob BLOB\t..\n",
	} {
		t.Run(name, func(t *testing.T) {
			sha := craftedTree(t, r, entries)
			if err := r.WriteTreeTar(sha, io.Discard); !errors.Is(err, ErrUnsafePath) {
				t.Fatalf("err = %v, want ErrUnsafePath", err)
			}
		})
	}
	t.Run("absolute link", func(t *testing.T) {
		blob := strings.TrimSpace(gitIn(t, r.Dir, "/etc/passwd", "hash-object", "-w", "--stdin"))
		tree := strings.TrimSpace(gitIn(t, r.Dir, "120000 blob "+blob+"\tlink\n", "mktree"))
		sha := strings.TrimSpace(mustGit(t, r.Dir, "commit-tree", tree, "-m", "abs"))
		if err := r.WriteTreeTar(sha, io.Discard); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("err = %v, want ErrUnsafePath", err)
		}
	})
	t.Run("escaping relative link", func(t *testing.T) {
		blob := strings.TrimSpace(gitIn(t, r.Dir, "../../outside", "hash-object", "-w", "--stdin"))
		sub := strings.TrimSpace(gitIn(t, r.Dir, "120000 blob "+blob+"\tl\n", "mktree"))
		tree := strings.TrimSpace(gitIn(t, r.Dir, "040000 tree "+sub+"\td\n", "mktree"))
		sha := strings.TrimSpace(mustGit(t, r.Dir, "commit-tree", tree, "-m", "esc"))
		if err := r.WriteTreeTar(sha, io.Discard); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("err = %v, want ErrUnsafePath", err)
		}
	})
	t.Run("option-like sha", func(t *testing.T) {
		if err := r.WriteTreeTar("--format=%(objectname)", io.Discard); err == nil {
			t.Fatal("accepted an option as a sha")
		}
	})
}

func TestWriteTreeTarIgnoresReplaceRefs(t *testing.T) {
	r, head := newRepo(t, map[string]string{"a": "original\n"})
	var before bytes.Buffer
	if err := r.WriteTreeTar(head, &before); err != nil {
		t.Fatal(err)
	}
	orig := mustGit(t, r.Dir, "rev-parse", head+":a")
	other := strings.TrimSpace(gitIn(t, r.Dir, "replaced\n", "hash-object", "-w", "--stdin"))
	mustGit(t, r.Dir, "replace", orig, other)
	var after bytes.Buffer
	if err := r.WriteTreeTar(head, &after); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before.Bytes(), after.Bytes()) {
		t.Error("refs/replace changed the tree tar")
	}
}

func TestTarHeadersAreNormalized(t *testing.T) {
	r, head := newRepo(t, map[string]string{"a/b": "x"})
	var buf bytes.Buffer
	if err := r.WriteTreeTar(head, &buf); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Uid != 0 || h.Gid != 0 || h.ModTime.Unix() != 0 || h.Uname != "" {
			t.Errorf("%s: uid %d gid %d mtime %v uname %q", h.Name, h.Uid, h.Gid, h.ModTime, h.Uname)
		}
	}
}

func TestSymlinkChainEscapeRefused(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"x": "x"})
	dot := strings.TrimSpace(gitIn(t, r.Dir, ".", "hash-object", "-w", "--stdin"))
	out := strings.TrimSpace(gitIn(t, r.Dir, "a/../outside", "hash-object", "-w", "--stdin"))
	tree := strings.TrimSpace(gitIn(t, r.Dir, "120000 blob "+dot+"\ta\n120000 blob "+out+"\tb\n", "mktree"))
	sha := strings.TrimSpace(mustGit(t, r.Dir, "commit-tree", tree, "-m", "chain"))
	if err := r.WriteTreeTar(sha, io.Discard); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("err = %v, want ErrUnsafePath", err)
	}
}

func TestInTreeSymlinksAllowed(t *testing.T) {
	r, head := newRepo(t, map[string]string{
		"lib/real.js":  "x",
		"lib/alias.js": "->real.js",
		"up/link":      "->../lib/real.js",
		"self":         "->.",
		"via/self/hop": "->../../lib",
		"dangling":     "->does/not/exist",
	})
	if err := r.WriteTreeTar(head, io.Discard); err != nil {
		t.Fatalf("in-tree links refused: %v", err)
	}
}

func TestEmptyDirectoryKept(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"x": "x"})
	empty := strings.TrimSpace(gitIn(t, r.Dir, "", "mktree"))
	blob := strings.TrimSpace(gitIn(t, r.Dir, "x\n", "hash-object", "-w", "--stdin"))
	tree := strings.TrimSpace(gitIn(t, r.Dir, "040000 tree "+empty+"\tempty\n100644 blob "+blob+"\tx\n", "mktree"))
	sha := strings.TrimSpace(mustGit(t, r.Dir, "commit-tree", tree, "-m", "empty dir"))
	var buf bytes.Buffer
	if err := r.WriteTreeTar(sha, &buf); err != nil {
		t.Fatal(err)
	}
	if f, ok := readTar(t, buf.Bytes())["empty/"]; !ok || f.typ != tar.TypeDir {
		t.Error("empty directory missing from the tar")
	}
}

func TestSymlinkTargetsCheckedAsRawBytes(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"x": "x"})
	obj := func(content string) string {
		return strings.TrimSpace(gitIn(t, r.Dir, content, "hash-object", "-w", "--stdin"))
	}
	// b's target ends in a newline. The check must see the same bytes the archive writes, or a crafted chain
	// could be validated under a different target than the one extracted.
	dot, nl, out := obj("."), obj("a\n"), obj("b/../outside")
	tree := strings.TrimSpace(gitIn(t, r.Dir, "120000 blob "+dot+"\ta\n120000 blob "+nl+"\tb\n120000 blob "+out+"\tc\n", "mktree"))
	sha := strings.TrimSpace(mustGit(t, r.Dir, "commit-tree", tree, "-m", "nl"))
	var buf bytes.Buffer
	if err := r.WriteTreeTar(sha, &buf); err != nil {
		t.Fatalf("WriteTreeTar: %v", err)
	}
	if f := readTar(t, buf.Bytes())["b"]; f.linkname != "a\n" {
		t.Errorf("archived target %q, want the raw bytes", f.linkname)
	}
	links, err := r.linkTargets(sha, []treeEntry{{mode: "120000", oid: nl, path: "b"}})
	if err != nil || links["b"] != "a\n" {
		t.Errorf("checked target %q, want the raw bytes", links["b"])
	}
}

func TestTreeFSReadsCommittedContent(t *testing.T) {
	r, head := newRepo(t, map[string]string{".nvmrc": "24.19.0\n", "dir/a": "a"})
	os.WriteFile(filepath.Join(r.Dir, ".nvmrc"), []byte("edited\n"), 0o644)
	fsys := r.TreeFS(head)
	if b, err := fs.ReadFile(fsys, ".nvmrc"); err != nil || string(b) != "24.19.0\n" {
		t.Fatalf("read %q %v: want the committed content", b, err)
	}
	if _, err := fs.ReadFile(fsys, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	if _, err := fs.ReadFile(fsys, "dir"); err == nil {
		t.Error("read a directory as a file")
	}
	if _, err := fs.ReadFile(fsys, "../x"); err == nil {
		t.Error("invalid path accepted")
	}
}

func TestTreeFSRefusesSymlinks(t *testing.T) {
	r, head := newRepo(t, map[string]string{".node-version": "24\n", ".nvmrc": "->.node-version"})
	if _, err := fs.ReadFile(r.TreeFS(head), ".nvmrc"); !errors.Is(err, ErrSymlink) {
		t.Errorf("err = %v, want ErrSymlink", err)
	}
}

func TestRemoteRepoUsesTheFirstURL(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"a": "a"})
	mustGit(t, r.Dir, "remote", "add", "origin", "https://github.com/o/r.git")
	mustGit(t, r.Dir, "config", "--add", "remote.origin.url", "https://mirror.example/o/r.git")
	if o, n, ok := r.RemoteRepo("origin"); !ok || o+"/"+n != "o/r" {
		t.Errorf("got %s/%s %v", o, n, ok)
	}
}
