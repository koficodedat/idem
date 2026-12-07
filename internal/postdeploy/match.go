package postdeploy

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// maxQuoted bounds text from outside (the hosted site, a job's output) in a message.
const maxQuoted = 40

// quote returns s quoted, with control characters escaped, and cut to maxQuoted characters with "…" after the
// closing quote. Text from the hosted site goes through it before it reaches a message.
func quote(s string) string {
	r := []rune(s)
	if len(r) <= maxQuoted {
		return strconv.Quote(s)
	}
	return strconv.Quote(string(r[:maxQuoted])) + "…"
}

// CheckEntry compares the first capture group of pattern over the local file and over the hosted page.
// Both must match, and the captures must be equal and non-empty.
func CheckEntry(local, hosted []byte, pattern string) (ok bool, msg string) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false, fmt.Sprintf("entry pattern: %v", err)
	}
	if re.NumSubexp() < 1 {
		return false, "entry pattern needs a capture group"
	}
	l, lok := capture(re, local)
	h, hok := capture(re, hosted)
	switch {
	case !lok && !hok:
		return false, "entry pattern: no match in this commit's file or in the hosted page"
	case !lok:
		return false, "entry pattern: no match in this commit's file"
	case !hok:
		return false, "entry pattern: no match in the hosted page"
	case l == "" || h == "":
		return false, "entry pattern: the capture group is empty"
	case l != h:
		return false, fmt.Sprintf("hosted serves %s, this commit builds %s", quote(h), quote(l))
	}
	return true, ""
}

func capture(re *regexp.Regexp, b []byte) (string, bool) {
	m := re.FindSubmatch(b)
	if m == nil {
		return "", false
	}
	return string(m[1]), true
}

// CheckHealth reads the JSON object in body. Each field of expect must be there and equal its value, with its JSON
// type, and field must hold a prefix of sha, at least 7 characters long. The expected fields are checked first, in
// name order: a site that says it is not ok says the most.
func CheckHealth(body []byte, field string, expect map[string]any, sha string) (ok bool, msg string) {
	var parsed any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false, "health response is not JSON"
	}
	doc, isObject := parsed.(map[string]any)
	if !isObject {
		return false, "health response is not a JSON object"
	}
	for _, k := range slices.Sorted(maps.Keys(expect)) {
		got, found := doc[k]
		switch {
		case !found:
			return false, fmt.Sprintf("health response has no %q field", k)
		case !sameJSON(got, expect[k]):
			return false, fmt.Sprintf("health field %q is %s, want %s", k, shown(got), shown(expect[k]))
		}
	}
	v, found := doc[field]
	if !found {
		return false, fmt.Sprintf("health response has no %q field", field)
	}
	s, isStr := v.(string)
	if !isStr {
		return false, fmt.Sprintf("health field %q is not a string", field)
	}
	switch {
	case len(s) < 7:
		return false, fmt.Sprintf("health sha %s is too short (at least 7 characters)", quote(s))
	case !strings.HasPrefix(sha, s):
		return false, fmt.Sprintf("health sha %s is not this commit (%s…)", quote(s), short(sha))
	}
	return true, ""
}

// sameJSON reports whether a decoded JSON value equals an expected one from the config: a bool, a string or a number
// (an int from YAML equals the same float64 from JSON).
func sameJSON(got, want any) bool {
	switch w := want.(type) {
	case int:
		g, isNum := got.(float64)
		return isNum && g == float64(w)
	case float64:
		g, isNum := got.(float64)
		return isNum && g == w
	case bool, string:
		return got == want
	}
	return false
}

// shown is a JSON value for a message: a string quoted, anything else as JSON; either cut to maxQuoted characters.
func shown(v any) string {
	if s, isStr := v.(string); isStr {
		return quote(s)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "an unreadable value"
	}
	return clip(string(b), maxQuoted)
}
