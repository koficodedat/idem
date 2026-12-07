package status

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Target is the description of a post-deploy target's status (design §4.9):
//
//	success: idem/1 tree=<hex> post-deploy=<name> v=<idem version> <seconds>s
//	failure: idem/1 tree=<hex> post-deploy=<name> failed: <job>[,<job>...]
//	error:   idem/1 tree=<hex> post-deploy=<name> not tested: <reason>
//	pending: idem/1 tree=<hex> post-deploy=<name> running
type Target struct {
	State   string   // "success" | "failure" | "error" | "pending"
	Tree    string   // 40 or 64 hex
	Name    string   // the target name
	Version string   // success only
	Seconds int      // success only
	Failed  []string // failure only
	Reason  string   // error only
}

// TargetContext is the commit-status context a target posts.
func TargetContext(name string) string { return Context + "/" + name }

// FormatTarget renders a description, cut to MaxDescription characters with "…".
func FormatTarget(t Target) string {
	prefix := "idem/1 tree=" + t.Tree + " post-deploy=" + t.Name
	switch t.State {
	case "success":
		return prefix + " v=" + t.Version + " " + strconv.Itoa(t.Seconds) + "s"
	case "failure":
		p := prefix + " failed: "
		s := p + strings.Join(t.Failed, ",")
		if utf8.RuneCountInString(s) <= MaxDescription {
			return s
		}
		// Keep whole names only, in order, then "…", as Format does.
		budget := MaxDescription - utf8.RuneCountInString(p) - 1
		var kept []string
		used := 0
		for _, n := range t.Failed {
			add := utf8.RuneCountInString(n)
			if len(kept) > 0 {
				add++ // the comma
			}
			if used+add > budget {
				break
			}
			kept = append(kept, n)
			used += add
		}
		return p + strings.Join(kept, ",") + "…"
	case "error":
		// The reason may carry text from outside: no newlines, no C0 or C1 controls, and no format characters (Cf:
		// bidi overrides and isolates, zero-width characters), which could reorder or hide what a reader sees.
		reason := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				return ' '
			}
			return r
		}, t.Reason)
		s := prefix + " not tested: " + reason
		if utf8.RuneCountInString(s) <= MaxDescription {
			return s
		}
		return string([]rune(s)[:MaxDescription-1]) + "…"
	default:
		return prefix + " running"
	}
}

const targetHead = `^idem/1 tree=([0-9a-f]{40}|[0-9a-f]{64}) post-deploy=([a-z0-9][a-z0-9-]*) `

var (
	targetOKRe      = regexp.MustCompile(targetHead + `v=([0-9A-Za-z.+-]+) (\d+)s$`)
	targetFailRe    = regexp.MustCompile(targetHead + `failed: ((?:[a-z0-9][a-z0-9-]*)(?:,[a-z0-9][a-z0-9-]*)*)?(…)?$`)
	targetErrRe     = regexp.MustCompile(targetHead + `not tested: (.+)$`)
	targetPendingRe = regexp.MustCompile(targetHead + `running$`)
)

// ParseTarget reads a description back. Anything that isn't a well-formed target line gives ok=false.
func ParseTarget(desc string) (Target, bool) {
	if m := targetOKRe.FindStringSubmatch(desc); m != nil {
		secs, err := strconv.Atoi(m[4])
		if err != nil {
			return Target{}, false
		}
		return Target{State: "success", Tree: m[1], Name: m[2], Version: m[3], Seconds: secs}, true
	}
	if m := targetFailRe.FindStringSubmatch(desc); m != nil && (m[3] != "" || m[4] != "") {
		t := Target{State: "failure", Tree: m[1], Name: m[2]}
		if m[3] != "" {
			t.Failed = strings.Split(m[3], ",")
		}
		return t, true
	}
	if m := targetErrRe.FindStringSubmatch(desc); m != nil {
		return Target{State: "error", Tree: m[1], Name: m[2], Reason: m[3]}, true
	}
	if m := targetPendingRe.FindStringSubmatch(desc); m != nil {
		return Target{State: "pending", Tree: m[1], Name: m[2]}, true
	}
	return Target{}, false
}
