package postdeploy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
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
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // numbers compare exactly, never through a rounded float64
	if err := dec.Decode(&parsed); err != nil {
		return false, "health response is not JSON"
	}
	if _, err := dec.Token(); err != io.EOF { // one value and nothing after it, not even a stray ] or }
		return false, "health response is not JSON"
	}
	doc, isObject := parsed.(map[string]any)
	if !isObject {
		return false, "health response is not a JSON object"
	}
	// Field names come from the config and may be long: messages quote them cut, like text from the site.
	for _, k := range slices.Sorted(maps.Keys(expect)) {
		got, found := doc[k]
		switch {
		case !found:
			return false, fmt.Sprintf("health response has no %s field", quote(k))
		case !sameJSON(got, expect[k]):
			return false, fmt.Sprintf("health field %s is %s, want %s", quote(k), shown(got), shown(expect[k]))
		}
	}
	v, found := doc[field]
	if !found {
		return false, fmt.Sprintf("health response has no %s field", quote(field))
	}
	s, isStr := v.(string)
	if !isStr {
		return false, fmt.Sprintf("health field %s is not a string", quote(field))
	}
	switch {
	case len(s) < 7:
		return false, fmt.Sprintf("health sha %s is too short (at least 7 characters)", quote(s))
	case !strings.HasPrefix(sha, s):
		return false, fmt.Sprintf("health sha %s is not this commit (%s…)", quote(s), short(sha))
	}
	return true, ""
}

// sameJSON reports whether a decoded JSON value (numbers as json.Number) equals an expected one from the config: a
// bool, a string or a number. Numbers compare by exact value, so 2 equals 2.0 and 1e3 equals 1000, but no integer
// equals its rounded neighbor.
func sameJSON(got, want any) bool {
	var w *big.Rat
	switch x := want.(type) {
	case int:
		w = big.NewRat(int64(x), 1)
	case float64:
		// The decimal the config wrote (0.1, not the binary value nearest it); nil for Inf or NaN.
		w, _ = new(big.Rat).SetString(strconv.FormatFloat(x, 'g', -1, 64))
	case bool, string:
		return got == want
	default:
		return false
	}
	n, isNum := got.(json.Number)
	// A longer number than any value worth expecting is refused unread: parsing a 4 MiB one exactly takes seconds.
	if !isNum || w == nil || len(n) > maxNumber {
		return false
	}
	g, parsed := new(big.Rat).SetString(n.String())
	return parsed && g.Cmp(w) == 0
}

// maxNumber bounds the digits of a JSON number sameJSON compares.
const maxNumber = 64

// shown is a JSON value for a message. A string is quoted (escaping every control, format and other unprintable
// rune) and cut; an object or a list is named by its kind only, since its text could carry anything; a number, true,
// false or null is ASCII and is cut.
func shown(v any) string {
	switch x := v.(type) {
	case string:
		return quote(x)
	case map[string]any:
		return "an object"
	case []any:
		return "a list"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "an unreadable value"
	}
	return clip(string(b), maxQuoted)
}
