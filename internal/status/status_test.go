package status

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// Ported from beta scripts/local-ci/attest.test.ts, extended for v1 fields.

var tree = strings.Repeat("a", 40)

func TestSuccessRoundTrip(t *testing.T) {
	for _, a := range []Attestation{
		{OK: true, Tree: tree, Platform: "linux/arm64", Version: "0.1.0", Seconds: 93},
		{OK: true, Tree: tree, Platform: "linux/amd64", Version: "0.12.3-rc.1", Seconds: 0, Reused: "77de01c"},
		{OK: true, Tree: strings.Repeat("b", 64), Platform: "linux/arm64", Version: "1.0.0", Seconds: 600},
	} {
		s := Format(a)
		if utf8.RuneCountInString(s) > MaxDescription {
			t.Errorf("%q is %d characters", s, len(s))
		}
		got, ok := Parse(s)
		if !ok || !reflect.DeepEqual(got, a) {
			t.Errorf("Parse(%q) = %+v %v, want %+v", s, got, ok, a)
		}
	}
	if got := Format(Attestation{OK: true, Tree: tree, Platform: "linux/arm64", Version: "0.1.0", Seconds: 93, Reused: "77de01c"}); got != "idem/1 tree="+tree+" img=linux/arm64 v=0.1.0 93s reused=77de01c" {
		t.Errorf("format %q", got)
	}
}

func TestFailureRoundTripAndTruncation(t *testing.T) {
	a := Attestation{Tree: tree, Failed: []string{"e2e", "audit"}}
	if s := Format(a); s != "idem/1 tree="+tree+" failed: e2e,audit" {
		t.Errorf("format %q", s)
	}
	if got, ok := Parse(Format(a)); !ok || !reflect.DeepEqual(got, a) {
		t.Errorf("round trip %+v", got)
	}
	var many []string
	for i := range 30 {
		many = append(many, "job-number-"+string(rune('a'+i)))
	}
	s := Format(Attestation{Tree: tree, Failed: many})
	if utf8.RuneCountInString(s) > MaxDescription || !strings.HasSuffix(s, "…") {
		t.Fatalf("%q (%d)", s, utf8.RuneCountInString(s))
	}
	got, ok := Parse(s)
	if !ok || !got.Cut || got.Failed[0] != "job-number-a" {
		t.Fatalf("parse truncated: %+v %v", got, ok)
	}
	for _, f := range got.Failed {
		if !strings.HasPrefix(f, "job-number-") || len(f) != len("job-number-a") {
			t.Errorf("partial job name %q kept", f)
		}
	}
}

func TestTruncationNeverKeepsAPartialName(t *testing.T) {
	long := strings.Repeat("x", 100)
	s := Format(Attestation{Tree: tree, Failed: []string{long, "e2e"}})
	if !strings.HasSuffix(s, " failed: …") {
		t.Fatalf("%q: a name that can't fit must not be cut", s)
	}
	got, ok := Parse(s)
	if !ok || !got.Cut || len(got.Failed) != 0 {
		t.Fatalf("parse %+v %v", got, ok)
	}
}

func TestParseRejects(t *testing.T) {
	for _, s := range []string{
		"", "v1 tree=" + tree + " 93s", // the old local-ci format
		"idem/2 tree=" + tree + " img=linux/arm64 v=0.1.0 9s",
		"idem/1 tree=" + tree[:39] + " img=linux/arm64 v=0.1.0 9s",
		"idem/1 tree=" + tree + " img=windows/amd64 v=0.1.0 9s",
		"idem/1 tree=" + tree + " img=linux/arm64 v=0.1.0 9s extra",
		"idem/1 tree=" + tree + " failed: E2E",
		"idem/1 tree=" + strings.ToUpper(tree) + " failed: e2e",
		"idem/1 tree=" + tree + " failed: e2e,,audit",
		"idem/1 tree=" + tree + " failed: ,e2e",
		"idem/1 tree=" + tree + " failed: e2e,",
		"idem/1 tree=" + tree + " failed: ",
	} {
		if a, ok := Parse(s); ok {
			t.Errorf("Parse(%q) accepted: %+v", s, a)
		}
	}
}
