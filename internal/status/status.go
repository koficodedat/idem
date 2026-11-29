// Package status formats and parses the `idem` commit-status description, version 1 (design §7.1):
//
//	success: idem/1 tree=<40|64 hex> img=<os/arch> v=<idem version> <seconds>s[ reused=<7 hex>]
//	failure: idem/1 tree=<40|64 hex> failed: <job>[,<job>...]
//
// GitHub allows 140 characters; a long failure list is cut with "…".
package status

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Context is the commit-status context idem posts.
const Context = "idem"

// MaxDescription is GitHub's limit for a status description.
const MaxDescription = 140

// Attestation is what a description says.
type Attestation struct {
	OK       bool
	Tree     string
	Platform string   // success only
	Version  string   // success only
	Seconds  int      // success only
	Reused   string   // success only, 7 hex, optional
	Failed   []string // failure only
	Cut      bool     // failure list was truncated
}

// Format renders a description. Failed jobs are listed in the order given (config order).
func Format(a Attestation) string {
	if a.OK {
		s := "idem/1 tree=" + a.Tree + " img=" + a.Platform + " v=" + a.Version + " " + strconv.Itoa(a.Seconds) + "s"
		if a.Reused != "" {
			s += " reused=" + a.Reused
		}
		return s
	}
	s := "idem/1 tree=" + a.Tree + " failed: " + strings.Join(a.Failed, ",")
	if utf8.RuneCountInString(s) <= MaxDescription {
		return s
	}
	r := []rune(s)
	cut := string(r[:MaxDescription-1])
	if i := strings.LastIndexByte(cut, ','); i > len("idem/1 tree=")+len(a.Tree)+len(" failed: ") {
		cut = cut[:i] // drop a partial job name
	}
	return cut + "…"
}

var (
	okRe   = regexp.MustCompile(`^idem/1 tree=([0-9a-f]{40}|[0-9a-f]{64}) img=(linux/(?:amd64|arm64)) v=([0-9A-Za-z.+-]+) (\d+)s(?: reused=([0-9a-f]{7}))?$`)
	failRe = regexp.MustCompile(`^idem/1 tree=([0-9a-f]{40}|[0-9a-f]{64}) failed: ([a-z0-9,-]+)(…)?$`)
)

// Parse reads a description back. Anything that isn't a well-formed idem/1 line gives ok=false.
func Parse(desc string) (Attestation, bool) {
	if m := okRe.FindStringSubmatch(desc); m != nil {
		secs, err := strconv.Atoi(m[4])
		if err != nil {
			return Attestation{}, false
		}
		return Attestation{OK: true, Tree: m[1], Platform: m[2], Version: m[3], Seconds: secs, Reused: m[5]}, true
	}
	if m := failRe.FindStringSubmatch(desc); m != nil {
		return Attestation{Tree: m[1], Failed: strings.Split(m[2], ","), Cut: m[3] != ""}, true
	}
	return Attestation{}, false
}
