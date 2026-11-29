package git

import (
	"strings"
	"testing"
)

// Ported from duly scripts/local-ci/refs.test.ts ("pre-push stdin").

var (
	head = strings.Repeat("a", 40)
	old  = strings.Repeat("b", 40)
	zero = strings.Repeat("0", 40)
)

func line(ref, local, remoteRef, remote string) string {
	return ref + " " + local + " " + remoteRef + " " + remote + "\n"
}

func TestSelectAndSecretsRange(t *testing.T) {
	t.Run("branch push of HEAD scans remote..local", func(t *testing.T) {
		p, err := Select(ParsePrePush(line("refs/heads/x", head, "refs/heads/x", old)), head)
		if err != nil || len(p) != 1 {
			t.Fatalf("%v %v", p, err)
		}
		if got := SecretsRange(p[0], "origin", "main", true); got != old+".."+head {
			t.Errorf("range %s", got)
		}
	})
	t.Run("new branch scans remote/default..local", func(t *testing.T) {
		p, _ := Select(ParsePrePush(line("refs/heads/new", head, "refs/heads/new", zero)), head)
		if got := SecretsRange(p[0], "origin", "main", true); got != "origin/main.."+head {
			t.Errorf("range %s", got)
		}
	})
	t.Run("unknown remote sha falls back", func(t *testing.T) {
		p, _ := Select(ParsePrePush(line("refs/heads/x", head, "refs/heads/x", old)), head)
		if got := SecretsRange(p[0], "upstream", "trunk", false); got != "upstream/trunk.."+head {
			t.Errorf("range %s", got)
		}
	})
	t.Run("deletion ignored", func(t *testing.T) {
		p, err := Select(ParsePrePush(line("(delete)", zero, "refs/heads/gone", old)), head)
		if err != nil || len(p) != 0 {
			t.Fatalf("%v %v", p, err)
		}
	})
	t.Run("tag ignored", func(t *testing.T) {
		p, err := Select(ParsePrePush(line("refs/tags/v1", old, "refs/tags/v1", zero)), head)
		if err != nil || len(p) != 0 {
			t.Fatalf("%v %v", p, err)
		}
	})
	t.Run("two refs both HEAD", func(t *testing.T) {
		p, err := Select(ParsePrePush(line("refs/heads/a", head, "refs/heads/a", old)+line("refs/heads/b", head, "refs/heads/b", zero)), head)
		if err != nil || len(p) != 2 {
			t.Fatalf("%v %v", p, err)
		}
	})
	t.Run("not HEAD refused", func(t *testing.T) {
		_, err := Select(ParsePrePush(line("refs/heads/other", old, "refs/heads/other", zero)), head)
		if err == nil || !strings.Contains(err.Error(), "is not HEAD") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("one of two not HEAD refused", func(t *testing.T) {
		_, err := Select(ParsePrePush(line("refs/heads/a", head, "refs/heads/a", old)+line("refs/heads/b", old, "refs/heads/b", zero)), head)
		if err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("ref with unicode whitespace is not dropped", func(t *testing.T) {
		ref := "refs/heads/feature\u00a0x"
		refs := ParsePrePush(line(ref, old, ref, zero))
		if len(refs) != 1 || refs[0].LocalRef != ref {
			t.Fatalf("parsed %v", refs)
		}
		if _, err := Select(refs, head); err == nil {
			t.Fatal("non-HEAD push with a unicode ref name was not refused")
		}
	})
	t.Run("malformed lines skipped", func(t *testing.T) {
		if got := ParsePrePush("garbage\n\n" + line("refs/heads/a", head, "refs/heads/a", old)); len(got) != 1 {
			t.Fatalf("%v", got)
		}
	})
}
