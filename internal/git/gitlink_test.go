package git

import (
	"path/filepath"
	"testing"
)

func TestGitlinkFindsASubmodule(t *testing.T) {
	r, head := newRepo(t, map[string]string{"a": "a"})
	if got, err := r.Gitlink(head); err != nil || got != "" {
		t.Fatalf("a tree without submodules: got %q, %v", got, err)
	}
	sub, _ := newRepo(t, map[string]string{"b": "b"})
	mustGit(t, r.Dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub.Dir, "deps/sub")
	mustGit(t, r.Dir, "commit", "-q", "-m", "sub")
	head, _ = r.Head()
	got, err := r.Gitlink(head)
	if err != nil || got != "deps/sub" {
		t.Fatalf("got %q, %v; want deps/sub", got, err)
	}
}

func TestGitlinkOfAMissingCommitIsAnError(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"a": "a"})
	if _, err := r.Gitlink("1111111111111111111111111111111111111111"); err == nil {
		t.Fatal("want an error for a commit that is not here")
	}
}

func TestCommonConfigTrueReadsOnlyTheReposOwnConfig(t *testing.T) {
	r, _ := newRepo(t, map[string]string{"a": "a"})
	if r.CommonConfigTrue("idem.hub") {
		t.Fatal("unset must read as false")
	}
	mustGit(t, r.Dir, "config", "--file", filepath.Join(r.CommonDir, "config"), "idem.hub", "true")
	if !r.CommonConfigTrue("idem.hub") {
		t.Fatal("set in the common config must read as true")
	}
	mustGit(t, r.Dir, "config", "--file", filepath.Join(r.CommonDir, "config"), "idem.hub", "no")
	if r.CommonConfigTrue("idem.hub") {
		t.Fatal("any value but true reads as false")
	}
}
