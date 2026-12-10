package status

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestNoticeFormats(t *testing.T) {
	p := "idem/1 tree=" + tree + " "
	for _, c := range []struct {
		name, got, want string
	}{
		{"queued with place and wait", FormatQueued(tree, 2, "6m"), p + "queued #2 · ~6m"},
		{"queued with place only", FormatQueued(tree, 1, ""), p + "queued #1"},
		{"queued with nothing known", FormatQueued(tree, 0, ""), p + "queued"},
		{"running with everything", FormatRunning(tree, 5, 8, "e2e", "2m10s", "4m"), p + "running 5/8 · e2e 2m10s · ~4m left"},
		{"running with counts only", FormatRunning(tree, 0, 3, "", "", ""), p + "running 0/3"},
		{"running with nothing known", FormatRunning(tree, 0, 0, "", "", ""), p + "running"},
		{"running job without time", FormatRunning(tree, 1, 2, "audit", "", ""), p + "running 1/2 · audit"},
		{"not tested", FormatNotTested(tree, "e2e too slow twice (8m timeout)"), p + "not tested: e2e too slow twice (8m timeout)"},
		{"superseded", FormatSuperseded(tree, "9a8b7c6d5e4f"), p + "cancelled: superseded by 9a8b7c6"},
		{"cancelled", FormatCancelled(tree), p + "cancelled: by the owner"},
	} {
		if c.got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, c.got, c.want)
		}
	}
}

// Describe is the description the hub posts: the prefix naming the tree, then the text its outbox entry holds, as one
// line of at most MaxDescription characters.
func TestDescribePrefixesTheTreeAndCuts(t *testing.T) {
	p := "idem/1 tree=" + tree + " "
	if got := Describe(tree, "queued"); got != p+"queued" {
		t.Errorf("got %q", got)
	}
	if got := Describe(tree, "failed: e2e,audit"); got != p+"failed: e2e,audit" {
		t.Errorf("got %q", got)
	}
	if got := Describe(tree, "not tested:\n  no space"); got != p+"not tested: no space" {
		t.Errorf("got %q", got)
	}
	long := Describe(tree, strings.Repeat("word ", 60))
	if n := utf8.RuneCountInString(long); n != MaxDescription || !strings.HasSuffix(long, "…") || !strings.HasPrefix(long, p) {
		t.Errorf("%d runes: %q", n, long)
	}
	if _, ok := ParseNotice(long); !ok {
		t.Errorf("a cut description no longer parses: %q", long)
	}
}

func TestNoticeReasonIsOneShortLine(t *testing.T) {
	got := FormatNotTested(tree, "docker said:\n  no space\tleft  ")
	if want := "idem/1 tree=" + tree + " not tested: docker said: no space left"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := FormatNotTested(tree, " \n "); got != "idem/1 tree="+tree+" not tested: no reason given" {
		t.Errorf("empty reason: %q", got)
	}
	long := FormatNotTested(tree, strings.Repeat("word ", 60))
	if n := utf8.RuneCountInString(long); n != MaxDescription || !strings.HasSuffix(long, "…") {
		t.Errorf("long reason is %d characters: %q", n, long)
	}
	// A cut never leaves a trailing space before the ellipsis.
	if strings.HasSuffix(strings.TrimSuffix(long, "…"), " ") {
		t.Errorf("space before the ellipsis: %q", long)
	}
	for _, s := range []string{
		FormatQueued(tree, 3, strings.Repeat("x", 300)),
		FormatRunning(tree, 1, 2, strings.Repeat("j", 300), "1s", "2s"),
	} {
		if n := utf8.RuneCountInString(s); n > MaxDescription {
			t.Errorf("%d characters: %q", n, s)
		}
	}
}

func TestParseNotice(t *testing.T) {
	for _, c := range []struct {
		desc, detail string
	}{
		{FormatQueued(tree, 2, "6m"), "queued #2 · ~6m"},
		{FormatRunning(tree, 5, 8, "e2e", "2m10s", "4m"), "running 5/8 · e2e 2m10s · ~4m left"},
		{FormatNotTested(tree, "disk full"), "not tested: disk full"},
		{FormatSuperseded(tree, "9a8b7c6"), "cancelled: superseded by 9a8b7c6"},
		{FormatCancelled(tree), "cancelled: by the owner"},
		{"idem/1 tree=" + tree + " some future wording", "some future wording"},
		{"idem/1 tree=" + strings.Repeat("b", 64) + " queued", "queued"},
	} {
		n, ok := ParseNotice(c.desc)
		if !ok || n.Detail != c.detail || n.Tree != strings.Fields(strings.TrimPrefix(c.desc, "idem/1 tree="))[0] {
			t.Errorf("ParseNotice(%q) = %+v %v, want detail %q", c.desc, n, ok, c.detail)
		}
	}
}

func TestParseNoticeRejects(t *testing.T) {
	for _, s := range []string{
		"", "queued", "boom",
		"v1 tree=" + tree + " queued",
		"idem/2 tree=" + tree + " queued",
		"idem/1 tree=" + tree[:39] + " queued",
		"idem/1 tree=" + strings.ToUpper(tree) + " queued",
		"idem/1 tree=" + tree,       // no detail
		"idem/1 tree=" + tree + " ", // empty detail
		"idem/1 tree=" + tree + "  queued",
		"idem/1 tree=" + tree + " queued\nrunning",
	} {
		if n, ok := ParseNotice(s); ok {
			t.Errorf("ParseNotice(%q) accepted: %+v", s, n)
		}
	}
}

// The final formats must stay as they were: nothing existing changes.
func TestFinalFormatsUnchanged(t *testing.T) {
	if got := Format(Attestation{OK: true, Tree: tree, Platform: "linux/arm64", Version: "0.4.0", Seconds: 93}); got != "idem/1 tree="+tree+" img=linux/arm64 v=0.4.0 93s" {
		t.Errorf("success %q", got)
	}
	if got := Format(Attestation{Tree: tree, Failed: []string{"e2e", "audit"}}); got != "idem/1 tree="+tree+" failed: e2e,audit" {
		t.Errorf("failure %q", got)
	}
}

// Notices are not attestations: Parse must keep refusing them, so a notice never reads as a pass or a failure.
func TestNoticesAreNotAttestations(t *testing.T) {
	for _, s := range []string{
		FormatQueued(tree, 1, "1m"), FormatRunning(tree, 1, 2, "e2e", "1s", "1s"),
		FormatNotTested(tree, "x"), FormatSuperseded(tree, "9a8b7c6"), FormatCancelled(tree),
	} {
		if a, ok := Parse(s); ok {
			t.Errorf("Parse(%q) accepted: %+v", s, a)
		}
	}
}

// The hub keeps the text after the prefix in its outbox; QueuedText and RunningText are what FormatQueued and
// FormatRunning put there, so the two cannot drift apart.
func TestDetailTextMatchesTheFullFormats(t *testing.T) {
	p := "idem/1 tree=" + tree + " "
	if got, want := QueuedText(3, "12m"), FormatQueued(tree, 3, "12m"); p+got != want {
		t.Errorf("queued %q vs %q", got, want)
	}
	if got, want := RunningText(1, 3, "e2e", "", ""), FormatRunning(tree, 1, 3, "e2e", "", ""); p+got != want {
		t.Errorf("running %q vs %q", got, want)
	}
}

// A run that waits because the hub stopped dispatching says why, in a line that still starts like any queued line and
// still parses as a notice.
func TestPausedText(t *testing.T) {
	got := PausedText("Docker is not answering")
	if got != "queued · Docker is not answering" {
		t.Errorf("PausedText = %q", got)
	}
	n, ok := ParseNotice("idem/1 tree=" + tree + " " + got)
	if !ok || n.Detail != got {
		t.Errorf("ParseNotice = %+v, %v", n, ok)
	}
	if _, ok := Parse("idem/1 tree=" + tree + " " + got); ok {
		t.Error("a paused notice parsed as an attestation")
	}
}

func TestWaitText(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{0, "1m"}, {20 * time.Second, "1m"}, {time.Minute, "1m"}, {61 * time.Second, "2m"}, {12*time.Minute + 10*time.Second, "13m"},
		{59 * time.Minute, "59m"}, {60 * time.Minute, "1h"}, {75 * time.Minute, "1h15m"}, {26 * time.Hour, "26h"},
	} {
		if got := Wait(c.d); got != c.want {
			t.Errorf("Wait(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}
