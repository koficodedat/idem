package postdeploy

import (
	"encoding/json"
	"fmt"
	"regexp"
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

// CheckHealth reads field from the JSON body. Its value must be a prefix of sha, at least 7 characters long.
func CheckHealth(body []byte, field, sha string) (ok bool, msg string) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return false, "health response is not JSON"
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
