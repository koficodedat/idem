package postdeploy

import (
	"strings"
	"testing"
)

const entryPattern = `/assets/(index-[\w-]+\.js)`

func TestCheckEntry(t *testing.T) {
	page := func(name string) []byte {
		return []byte(`<script src="/assets/` + name + `"></script>`)
	}
	cases := []struct {
		name          string
		local, hosted []byte
		pattern       string
		ok            bool
		msg           string
	}{
		{"equal", page("index-ab12.js"), page("index-ab12.js"), entryPattern, true, ""},
		{"different", page("index-cd34.js"), page("index-ab12.js"), entryPattern, false,
			`hosted serves "index-ab12.js", this commit builds "index-cd34.js"`},
		{"no match local", []byte("<html></html>"), page("index-ab12.js"), entryPattern, false, "this commit"},
		{"no match hosted", page("index-ab12.js"), []byte("<html></html>"), entryPattern, false, "hosted"},
		{"no match either", []byte("a"), []byte("b"), entryPattern, false, "no match"},
		{"empty capture", []byte("x=;"), []byte("x=;"), `x=(\w*);`, false, "empty"},
		{"bad pattern", []byte("a"), []byte("a"), `(`, false, "pattern"},
		{"no capture group", []byte("a"), []byte("a"), `a`, false, "capture"},
		// Documents the limit: an HTML-only change with the same asset name passes.
		{"html-only change", []byte(`<h1>old</h1><script src="/assets/index-ab12.js">`),
			[]byte(`<h1>new</h1><script src="/assets/index-ab12.js">`), entryPattern, true, ""},
	}
	for _, c := range cases {
		ok, msg := CheckEntry(c.local, c.hosted, c.pattern)
		if ok != c.ok || !strings.Contains(msg, c.msg) {
			t.Errorf("%s: got %v %q; want ok=%v msg containing %q", c.name, ok, msg, c.ok, c.msg)
		}
	}
}

func TestCheckHealth(t *testing.T) {
	const sha = "9a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b"
	cases := []struct {
		name, body, field string
		ok                bool
		msg               string
	}{
		{"full sha", `{"sha":"` + sha + `"}`, "sha", true, ""},
		{"7 char prefix", `{"sha":"9a0b1c2"}`, "sha", true, ""},
		{"6 chars", `{"sha":"9a0b1c"}`, "sha", false, `health sha "9a0b1c" is too short`},
		{"other commit", `{"sha":"3f1c2ab"}`, "sha", false, `health sha "3f1c2ab" is not this commit (9a0b1c2…)`},
		{"missing field", `{"version":"1"}`, "sha", false, `no "sha"`},
		{"not a string", `{"sha":5}`, "sha", false, `"sha"`},
		{"non-json", `<html>`, "sha", false, "not JSON"},
		{"custom field", `{"commit":"9a0b1c2d"}`, "commit", true, ""},
		{"default field name unused", `{"sha":"9a0b1c2d"}`, "commit", false, `no "commit"`},
	}
	for _, c := range cases {
		ok, msg := CheckHealth([]byte(c.body), c.field, sha)
		if ok != c.ok || !strings.Contains(msg, c.msg) {
			t.Errorf("%s: got %v %q; want ok=%v msg containing %q", c.name, ok, msg, c.ok, c.msg)
		}
	}
}

// Text from the hosted site is quoted and cut before it reaches a message.
func TestCheckQuotesAndBoundsHostedText(t *testing.T) {
	long := "index-" + strings.Repeat("x", 100) + "\n.js"
	_, msg := CheckEntry([]byte(`/assets/index-ab12.js`), []byte(`/assets/`+long), `/assets/(index-[^"]+\.js)`)
	if strings.Contains(msg, "\n") || strings.Count(msg, "x") > 40 || !strings.Contains(msg, `"…`) {
		t.Errorf("entry message %q: want the hosted name quoted and cut", msg)
	}
	_, msg = CheckHealth([]byte(`{"sha":"`+strings.Repeat("f", 60)+`\u0007"}`), "sha", strings.Repeat("a", 40))
	if strings.ContainsRune(msg, 7) || strings.Count(msg, "f") > 40 || !strings.Contains(msg, `"…`) {
		t.Errorf("health message %q: want the hosted sha quoted and cut", msg)
	}
}
