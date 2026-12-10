package client

import (
	"fmt"
	"regexp"
	"strconv"
)

var semver = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

func parse(v string) ([3]int, bool) {
	m := semver.FindStringSubmatch(v)
	if m == nil {
		return [3]int{}, false
	}
	var out [3]int
	for i := range out {
		out[i], _ = strconv.Atoi(m[i+1])
	}
	return out, true
}

// Skew is the one line to print when the CLI is newer than the hub, which restarts itself when idle (plan 7.2). It
// is empty when the versions match, when the hub is newer (an old CLI against a new hub works while the protocol
// matches), and when either is not a release version, such as a development build.
func Skew(hubVersion, cliVersion string) string {
	h, ok1 := parse(hubVersion)
	c, ok2 := parse(cliVersion)
	if !ok1 || !ok2 || !newer(c, h) {
		return ""
	}
	return fmt.Sprintf("the hub runs %d.%d.%d, this is %d.%d.%d: it restarts itself when idle", h[0], h[1], h[2], c[0], c[1], c[2])
}

// Older says whether release version a is older than release version b. A version that is not a release (a development
// build) is never older.
func Older(a, b string) bool {
	x, ok1 := parse(a)
	y, ok2 := parse(b)
	return ok1 && ok2 && newer(y, x)
}

func newer(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}
