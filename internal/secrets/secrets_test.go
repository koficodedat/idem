package secrets

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRejectsUnknownWithAndOddRanges(t *testing.T) {
	var log bytes.Buffer
	if _, err := (Scan{With: map[string]string{"mode": "x"}}).Run(context.Background(), &log); err == nil || !strings.Contains(err.Error(), "unknown with.mode") {
		t.Errorf("unknown with: %v", err)
	}
	for _, r := range []string{"--all", "main..HEAD; rm -rf /", "a..b"} {
		if rangeRe.MatchString(r) {
			t.Errorf("range %q accepted", r)
		}
	}
	if !rangeRe.MatchString("origin/main.."+strings.Repeat("a", 40)) || !rangeRe.MatchString(strings.Repeat("a", 40)) {
		t.Error("ordinary range or whole-history sha rejected")
	}
	if code, err := (Scan{}).Run(context.Background(), &log); code != 0 || err != nil {
		t.Errorf("no ranges: %d %v", code, err)
	}
}
