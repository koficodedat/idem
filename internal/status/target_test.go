package status

import (
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestTargetContext(t *testing.T) {
	if got := TargetContext("alpha"); got != "idem/alpha" {
		t.Errorf("TargetContext = %q", got)
	}
}

func TestTargetLongestSuccessFitsInDescription(t *testing.T) {
	s := FormatTarget(Target{
		State: "success", Tree: tree, Name: strings.Repeat("n", 40), Version: "0.0.0-dev", Seconds: 99999,
	})
	if n := utf8.RuneCountInString(s); n > MaxDescription {
		t.Errorf("%q is %d characters, want at most %d", s, n, MaxDescription)
	}
}

func TestTargetRoundTrip(t *testing.T) {
	for _, in := range []Target{
		{State: "success", Tree: tree, Name: "alpha", Version: "0.1.0", Seconds: 93},
		{State: "failure", Tree: tree, Name: "alpha", Failed: []string{"e2e-hosted", "smoke"}},
		{State: "error", Tree: strings.Repeat("b", 64), Name: "beta-2", Reason: "deploy did not finish in time"},
		{State: "pending", Tree: tree, Name: "alpha"},
	} {
		s := FormatTarget(in)
		if utf8.RuneCountInString(s) > MaxDescription {
			t.Errorf("%q is too long", s)
		}
		got, ok := ParseTarget(s)
		if !ok || !reflect.DeepEqual(got, in) {
			t.Errorf("ParseTarget(%q) = %+v %v, want %+v", s, got, ok, in)
		}
	}
	want := map[string]Target{
		"idem/1 tree=" + tree + " post-deploy=alpha v=0.1.0 93s":        {State: "success", Tree: tree, Name: "alpha", Version: "0.1.0", Seconds: 93},
		"idem/1 tree=" + tree + " post-deploy=alpha failed: a,b":        {State: "failure", Tree: tree, Name: "alpha", Failed: []string{"a", "b"}},
		"idem/1 tree=" + tree + " post-deploy=alpha not tested: no url": {State: "error", Tree: tree, Name: "alpha", Reason: "no url"},
		"idem/1 tree=" + tree + " post-deploy=alpha running":            {State: "pending", Tree: tree, Name: "alpha"},
	}
	for s, in := range want {
		if got := FormatTarget(in); got != s {
			t.Errorf("FormatTarget = %q, want %q", got, s)
		}
	}
}

func TestTargetReasonIsCleanedAndCut(t *testing.T) {
	long := FormatTarget(Target{State: "error", Tree: tree, Name: "alpha", Reason: strings.Repeat("x", 200)})
	if utf8.RuneCountInString(long) != MaxDescription || !strings.HasSuffix(long, "…") {
		t.Errorf("long reason: %q (%d)", long, utf8.RuneCountInString(long))
	}
	if _, ok := ParseTarget(long); !ok {
		t.Errorf("cut line does not parse: %q", long)
	}
	s := FormatTarget(Target{State: "error", Tree: tree, Name: "alpha", Reason: "bad\nline\r\x00\x1b[31mred\ttab"})
	for _, r := range s {
		if r < ' ' || r == 0x7f {
			t.Errorf("control character %q in %q", r, s)
		}
	}
	if got, ok := ParseTarget(s); !ok || got.Reason != "bad line   [31mred tab" {
		t.Errorf("cleaned reason %+v %v", got, ok)
	}
}

// A reason may carry text from outside. Besides C0 controls, the description holds no C1 control (U+009B is a
// one-byte CSI) and no format character (Cf: bidi overrides and isolates, zero-width characters, a BOM), which
// could reorder or hide what a reader of the status sees.
func TestTargetReasonHasNoFormatOrC1Characters(t *testing.T) {
	// Code points, so this file holds none of them: RLO, LRI, ZWSP, RLM, BOM, CSI, NEL, soft hyphen.
	var reason string
	for i, r := range []rune{0x202e, 0x2066, 0x200b, 0x200f, 0xfeff, 0x9b, 0x85, 0xad} {
		reason += string(rune('a'+i)) + string(r)
	}
	reason += "i"
	s := FormatTarget(Target{State: "error", Tree: tree, Name: "alpha", Reason: reason})
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			t.Errorf("rune %U in %q", r, s)
		}
	}
	if got, ok := ParseTarget(s); !ok || got.Reason != "a b c d e f g h i" {
		t.Errorf("cleaned reason %+v %v", got, ok)
	}
}

func TestTargetFailedListTruncation(t *testing.T) {
	var many []string
	for i := range 30 {
		many = append(many, "job-number-"+string(rune('a'+i)))
	}
	s := FormatTarget(Target{State: "failure", Tree: tree, Name: "alpha", Failed: many})
	if utf8.RuneCountInString(s) > MaxDescription || !strings.HasSuffix(s, "…") {
		t.Fatalf("%q (%d)", s, utf8.RuneCountInString(s))
	}
	got, ok := ParseTarget(s)
	if !ok || got.State != "failure" || got.Failed[0] != "job-number-a" {
		t.Fatalf("parse truncated: %+v %v", got, ok)
	}
	for _, f := range got.Failed {
		if len(f) != len("job-number-a") {
			t.Errorf("partial job name %q kept", f)
		}
	}
}

func TestTargetAndOrdinaryLinesStayApart(t *testing.T) {
	for _, in := range []Target{
		{State: "success", Tree: tree, Name: "alpha", Version: "0.1.0", Seconds: 1},
		{State: "failure", Tree: tree, Name: "alpha", Failed: []string{"a"}},
		{State: "error", Tree: tree, Name: "alpha", Reason: "r"},
		{State: "pending", Tree: tree, Name: "alpha"},
	} {
		if a, ok := Parse(FormatTarget(in)); ok {
			t.Errorf("Parse accepted %q as %+v", FormatTarget(in), a)
		}
	}
	for _, s := range []string{
		Format(Attestation{Tree: tree, Failed: []string{"e2e"}}),
		Format(Attestation{OK: true, Tree: tree, Platform: "linux/arm64", Version: "0.1.0", Seconds: 3}),
		"idem/1 tree=" + tree + " post-deploy=Bad_Name running",
		"idem/1 tree=abc post-deploy=alpha running",
		"idem/1 tree=" + tree + " post-deploy=alpha failed: ",
	} {
		if got, ok := ParseTarget(s); ok {
			t.Errorf("ParseTarget accepted %q as %+v", s, got)
		}
	}
}
