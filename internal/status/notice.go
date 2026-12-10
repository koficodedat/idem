package status

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Commit-status states idem posts under Context.
//
//	success  a pass (Format)
//	failure  a job failed by itself (Format)
//	pending  the commit is accepted and not finished: queued or running (FormatQueued, FormatRunning)
//	error    no verdict: not tested, superseded or cancelled (FormatNotTested, FormatSuperseded, FormatCancelled)
const (
	StateSuccess = "success"
	StateFailure = "failure"
	StatePending = "pending"
	StateError   = "error"
)

// The non-final and not-tested descriptions keep the prefix of success and failure, so each one names the tree:
//
//	pending: idem/1 tree=<hex> queued[ #<place>][ · ~<wait>]
//	pending: idem/1 tree=<hex> running[ <done>/<total>][ · <job>[ <elapsed>]][ · ~<left> left]
//	error:   idem/1 tree=<hex> not tested: <reason>
//	error:   idem/1 tree=<hex> cancelled: superseded by <7 hex>
//	error:   idem/1 tree=<hex> cancelled: by the owner
//
// Readers (verify) look only at the prefix and that something follows it, so the wording after it may change.

const sep = " · "

// FormatQueued renders a pending description for a commit that waits. A place below 1 and an empty wait are left
// out. wait is a duration such as "6m"; the text adds the "~".
func FormatQueued(tree string, place int, wait string) string {
	return fit(tree, QueuedText(place, wait))
}

// QueuedText is the text after the prefix of a queued description: what FormatQueued adds to "idem/1 tree=<tree> ".
func QueuedText(place int, wait string) string {
	s := "queued"
	if place >= 1 {
		s += " #" + strconv.Itoa(place)
	}
	if wait != "" {
		s += sep + "~" + wait
	}
	return s
}

// PausedText is the text of a queued description while the hub starts no runs: "queued · Docker is not answering". The
// reason replaces the place and the wait, which mean nothing until the hub starts again.
func PausedText(why string) string { return "queued" + sep + why }

// Wait renders an expected wait for FormatQueued: whole minutes, rounded up and at least one ("~1m"), or hours and
// minutes from an hour on ("1h15m"). A wait in minutes that jitters by seconds must not look like news.
func Wait(d time.Duration) string {
	m := int((d + time.Minute - 1) / time.Minute)
	switch {
	case m < 1:
		m = 1
	case m >= 60 && m%60 == 0:
		return strconv.Itoa(m/60) + "h"
	case m >= 60:
		return strconv.Itoa(m/60) + "h" + strconv.Itoa(m%60) + "m"
	}
	return strconv.Itoa(m) + "m"
}

// FormatRunning renders a pending description for a commit that runs. total below 1 leaves the count out; an empty
// job, elapsed or left is left out. elapsed and left are durations such as "2m10s"; the text adds the "~".
func FormatRunning(tree string, done, total int, job, elapsed, left string) string {
	return fit(tree, RunningText(done, total, job, elapsed, left))
}

// RunningText is the text after the prefix of a running description: what FormatRunning adds to the prefix.
func RunningText(done, total int, job, elapsed, left string) string {
	s := "running"
	if total >= 1 {
		s += " " + strconv.Itoa(done) + "/" + strconv.Itoa(total)
	}
	if job != "" {
		s += sep + oneLine(job)
		if elapsed != "" {
			s += " " + elapsed
		}
	}
	if left != "" {
		s += sep + "~" + left + " left"
	}
	return s
}

// FormatNotTested renders an error description: idem could not give a verdict, and says why. Long reasons are cut.
func FormatNotTested(tree, reason string) string {
	reason = oneLine(reason)
	if reason == "" {
		reason = "no reason given"
	}
	return fit(tree, "not tested: "+reason)
}

// FormatSuperseded renders an error description for a run that a newer commit of the branch replaced.
func FormatSuperseded(tree, newerSha string) string {
	if len(newerSha) > 7 {
		newerSha = newerSha[:7]
	}
	return fit(tree, "cancelled: superseded by "+newerSha)
}

// FormatCancelled renders an error description for a run its owner cancelled.
func FormatCancelled(tree string) string {
	return fit(tree, "cancelled: by the owner")
}

// Describe renders the description of a status from the text after the prefix: "idem/1 tree=<tree> " then text, on one
// line, cut to MaxDescription characters. The hub's outbox keeps that text; this is what goes to GitHub.
func Describe(tree, text string) string {
	return fit(tree, oneLine(text))
}

// oneLine collapses all white space, newlines included, to single spaces.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// fit adds the prefix and cuts the result to MaxDescription characters, ending in "…" when it cuts.
func fit(tree, detail string) string {
	s := "idem/1 tree=" + tree + " " + detail
	if utf8.RuneCountInString(s) <= MaxDescription {
		return s
	}
	r := []rune(s)[:MaxDescription-1]
	return strings.TrimRight(string(r), " ") + "…"
}

// Notice is a pending or error description read back.
type Notice struct {
	Tree   string
	Detail string // everything after the prefix, one line, not empty
}

var noticeRe = regexp.MustCompile(`^idem/1 tree=([0-9a-f]{40}|[0-9a-f]{64}) (\S[^\n]*)$`)

// ParseNotice reads the prefix of a description and what follows it. It does not judge the detail: a success or
// failure line parses too, so callers use it only on a state that cannot be one. Anything that isn't an idem/1 line
// with a tree and some text after it gives ok=false.
func ParseNotice(desc string) (Notice, bool) {
	m := noticeRe.FindStringSubmatch(desc)
	if m == nil {
		return Notice{}, false
	}
	return Notice{Tree: m[1], Detail: m[2]}, true
}
