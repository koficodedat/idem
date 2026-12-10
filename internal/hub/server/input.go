package server

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/koficodedat/idem/internal/hub/api"
)

// Limits on what a client may send. The hub does not trust the hook: a stray script on this machine can write to the
// socket too, and every string that reaches git or a file name is checked here first.
const (
	maxBody    = 1 << 20
	maxRemotes = 16
	maxRanges  = 64
	maxField   = 1024
)

var (
	shaRe    = regexp.MustCompile(`^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)
	shortRe  = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	remoteRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

var errBadSha = errors.New("sha must be 40 hex characters (64 for a sha256 repo), not all zeros")

// checkSha accepts a full commit sha. An all-zero id means "no commit" to git and would delete a ref.
func checkSha(sha string) error {
	if !shaRe.MatchString(sha) || strings.Trim(sha, "0") == "" {
		return errBadSha
	}
	return nil
}

// checkRef accepts a branch ref: refs/heads/ and a name git would take, without control characters or the
// sequences git forbids.
func checkRef(ref string) error {
	name, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || name == "" || len(ref) > maxField {
		return fmt.Errorf("ref must be a branch (refs/heads/<name>), got %q", clip(ref))
	}
	if strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.HasPrefix(name, "-") {
		return fmt.Errorf("not a valid branch name: %q", clip(ref))
	}
	for _, part := range strings.Split(name, "/") { // git checks every path component
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return fmt.Errorf("not a valid branch name: %q", clip(ref))
		}
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f || strings.ContainsRune(" ~^:?*[\\", c) {
			return fmt.Errorf("not a valid branch name: %q", clip(ref))
		}
	}
	return nil
}

func checkPath(p string) error {
	if !filepath.IsAbs(p) || len(p) > 4096 || strings.ContainsRune(p, 0) {
		return fmt.Errorf("repo_path must be an absolute path, got %q", clip(p))
	}
	return nil
}

func clip(s string) string {
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}

// checkRequest validates the cheap, deterministic parts of a submission. Everything that needs the repo is the
// resolver's and the validator's.
func checkRequest(q api.SubmitRequest) error {
	if err := checkPath(q.RepoPath); err != nil {
		return err
	}
	if err := checkSha(q.Sha); err != nil {
		return err
	}
	if err := checkRef(q.Ref); err != nil {
		return err
	}
	switch q.Class {
	case "", api.ClassHeld, api.ClassNormal, api.ClassReuse:
	default:
		return fmt.Errorf("unknown class %q", clip(string(q.Class)))
	}
	if len(q.Remotes) > maxRemotes || len(q.Ranges) > maxRanges {
		return errors.New("too many remotes or ranges")
	}
	for _, r := range q.Remotes {
		if !remoteRe.MatchString(r) {
			return fmt.Errorf("not a remote name: %q", clip(r))
		}
	}
	for _, r := range q.Ranges {
		if len(r) > maxField || strings.ContainsAny(r, "\x00\n\r") {
			return errors.New("a scan range is malformed")
		}
	}
	return nil
}
