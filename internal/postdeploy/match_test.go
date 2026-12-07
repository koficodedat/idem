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
		ok, msg := CheckHealth([]byte(c.body), c.field, nil, sha)
		if ok != c.ok || !strings.Contains(msg, c.msg) {
			t.Errorf("%s: got %v %q; want ok=%v msg containing %q", c.name, ok, msg, c.ok, c.msg)
		}
	}
}

// expect: each field must be there and equal its value, with its JSON type.
func TestCheckHealthExpect(t *testing.T) {
	const sha = "9a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b"
	okTrue := map[string]any{"ok": true}
	cases := []struct {
		name, body string
		expect     map[string]any
		ok         bool
		msg        string
	}{
		{"ok true", `{"ok":true,"sha":"9a0b1c2"}`, okTrue, true, ""},
		{"ok false", `{"ok":false,"sha":"9a0b1c2"}`, okTrue, false, `health field "ok" is false, want true`},
		{"ok missing", `{"sha":"9a0b1c2"}`, okTrue, false, `health response has no "ok" field`},
		{"ok a string", `{"ok":"true","sha":"9a0b1c2"}`, okTrue, false, `health field "ok" is "true", want true`},
		{"ok null", `{"ok":null,"sha":"9a0b1c2"}`, okTrue, false, `health field "ok" is null, want true`},
		{"not JSON", `<html>ok</html>`, okTrue, false, "health response is not JSON"},
		{"a JSON list", `[{"ok":true}]`, okTrue, false, "health response is not a JSON object"},
		{"expect checked before sha", `{"ok":false,"sha":"3f1c2ab"}`, okTrue, false, `"ok" is false`},
		{"sha still checked", `{"ok":true,"sha":"3f1c2ab"}`, okTrue, false, "is not this commit"},
		{"string value", `{"status":"pass","sha":"9a0b1c2"}`, map[string]any{"status": "pass"}, true, ""},
		{"string mismatch", `{"status":"fail","sha":"9a0b1c2"}`, map[string]any{"status": "pass"}, false, `health field "status" is "fail", want "pass"`},
		{"int equals float", `{"v":2.0,"sha":"9a0b1c2"}`, map[string]any{"v": 2}, true, ""},
		{"number mismatch", `{"v":3,"sha":"9a0b1c2"}`, map[string]any{"v": 2}, false, `health field "v" is 3, want 2`},
		{"string is not a number", `{"v":"2","sha":"9a0b1c2"}`, map[string]any{"v": 2}, false, `health field "v" is "2", want 2`},
		{"float equals float", `{"v":1.5,"sha":"9a0b1c2"}`, map[string]any{"v": 1.5}, true, ""},
		{"exponent equals int", `{"v":1e3,"sha":"9a0b1c2"}`, map[string]any{"v": 1000}, true, ""},
		// Above 2^53 a float64 rounds 9007199254740993 to its neighbor: integers compare exactly.
		{"large int neighbor", `{"v":9007199254740992,"sha":"9a0b1c2"}`, map[string]any{"v": 9007199254740993}, false, `"v" is 9007199254740992, want 9007199254740993`},
		{"large int equal", `{"v":9007199254740993,"sha":"9a0b1c2"}`, map[string]any{"v": 9007199254740993}, true, ""},
		{"two fields", `{"ok":true,"db":"up","sha":"9a0b1c2"}`, map[string]any{"ok": true, "db": "up"}, true, ""},
		{"first field in order fails", `{"ok":false,"db":"down","sha":"9a0b1c2"}`, map[string]any{"ok": true, "db": "up"}, false, `"db" is "down"`},
	}
	for _, c := range cases {
		ok, msg := CheckHealth([]byte(c.body), "sha", c.expect, sha)
		if ok != c.ok || !strings.Contains(msg, c.msg) {
			t.Errorf("%s: got %v %q; want ok=%v msg containing %q", c.name, ok, msg, c.ok, c.msg)
		}
	}
}

// What the site sent for an expected field is bounded in the message, whatever its type.
func TestCheckHealthExpectBoundsWhatItSaw(t *testing.T) {
	big := `{"ok":{"note":"` + strings.Repeat("y", 200) + `\n"},"sha":"9a0b1c2"}`
	_, msg := CheckHealth([]byte(big), "sha", map[string]any{"ok": true}, strings.Repeat("9", 40))
	if strings.Count(msg, "y") > 40 || strings.Contains(msg, "\n") || !strings.Contains(msg, "…") {
		t.Errorf("message %q: want what the site sent cut to 40 characters", msg)
	}
	_, msg = CheckHealth([]byte(`{"ok":"`+strings.Repeat("z", 200)+`"}`), "sha", map[string]any{"ok": true}, strings.Repeat("9", 40))
	if strings.Count(msg, "z") > 40 || !strings.Contains(msg, `"…`) {
		t.Errorf("message %q: want the string quoted and cut", msg)
	}
	// A field name comes from the config and may be long: it is cut too, missing or different.
	long := strings.Repeat("k", 500)
	for _, body := range []string{`{"sha":"9999999"}`, `{"` + long + `":false,"sha":"9999999"}`} {
		_, msg = CheckHealth([]byte(body), "sha", map[string]any{long: true}, strings.Repeat("9", 40))
		if strings.Count(msg, "k") > 40 || !strings.Contains(msg, `"…`) {
			t.Errorf("message %q: want the field name quoted and cut", msg)
		}
	}
	_, msg = CheckHealth([]byte(`{"sha":"9999999"}`), long, nil, strings.Repeat("9", 40))
	if strings.Count(msg, "k") > 40 {
		t.Errorf("message %q: want the sha field name cut", msg)
	}
}

// Text from the hosted site is quoted and cut before it reaches a message.
func TestCheckQuotesAndBoundsHostedText(t *testing.T) {
	long := "index-" + strings.Repeat("x", 100) + "\n.js"
	_, msg := CheckEntry([]byte(`/assets/index-ab12.js`), []byte(`/assets/`+long), `/assets/(index-[^"]+\.js)`)
	if strings.Contains(msg, "\n") || strings.Count(msg, "x") > 40 || !strings.Contains(msg, `"…`) {
		t.Errorf("entry message %q: want the hosted name quoted and cut", msg)
	}
	_, msg = CheckHealth([]byte(`{"sha":"`+strings.Repeat("f", 60)+`\u0007"}`), "sha", nil, strings.Repeat("a", 40))
	if strings.ContainsRune(msg, 7) || strings.Count(msg, "f") > 40 || !strings.Contains(msg, `"…`) {
		t.Errorf("health message %q: want the hosted sha quoted and cut", msg)
	}
}
