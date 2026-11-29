package git

import (
	"fmt"
	"strings"
)

// PushedRef is one line of git's pre-push stdin.
type PushedRef struct {
	LocalRef, LocalSha, RemoteRef, RemoteSha string
}

// IsZero reports an all-zero sha (a deletion or a new remote ref).
func IsZero(sha string) bool { return sha != "" && strings.Trim(sha, "0") == "" }

// ParsePrePush parses `<local ref> <local sha> <remote ref> <remote sha>` lines; malformed lines are skipped.
func ParsePrePush(stdin string) []PushedRef {
	var refs []PushedRef
	for _, line := range strings.Split(stdin, "\n") {
		// The protocol separates fields with single ASCII spaces; ref names may contain other whitespace.
		f := strings.Split(strings.TrimRight(line, "\r"), " ")
		if len(f) != 4 {
			continue
		}
		refs = append(refs, PushedRef{LocalRef: f[0], LocalSha: f[1], RemoteRef: f[2], RemoteSha: f[3]})
	}
	return refs
}

// Select keeps branch pushes (no deletions, no tags) and requires each to be HEAD, so one run tests exactly the
// commit that is pushed.
func Select(refs []PushedRef, head string) ([]PushedRef, error) {
	var pushes []PushedRef
	for _, r := range refs {
		if IsZero(r.LocalSha) || !strings.HasPrefix(r.RemoteRef, "refs/heads/") {
			continue
		}
		if r.LocalSha != head {
			return nil, fmt.Errorf("%s (%s) is not HEAD (%s). Check that branch out and push it on its own, so the run tests exactly what is pushed", r.LocalRef, short(r.LocalSha), short(head))
		}
		pushes = append(pushes, r)
	}
	return pushes, nil
}

// SecretsRange is the commit range the secrets scan reads for a push to remote. A new branch, or a remote sha
// this clone doesn't have, scans everything not on <remote>/<defaultBranch>.
func SecretsRange(p PushedRef, remote, defaultBranch string, remoteKnown bool) string {
	base := p.RemoteSha
	if IsZero(p.RemoteSha) || !remoteKnown {
		base = remote + "/" + defaultBranch
	}
	return base + ".." + p.LocalSha
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
