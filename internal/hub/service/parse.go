package service

import (
	"html"
	"regexp"
	"strings"
)

var plistBinary = regexp.MustCompile(`(?s)<key>ProgramArguments</key>\s*<array>\s*<string>([^<]*)</string>`)

// BinaryOf reads the idem a service file runs: the first ProgramArguments entry of a launchd plist, or the program
// of a systemd unit's ExecStart. It reads what Install wrote and nothing more general. ok is false for any other
// content, or an empty path.
func BinaryOf(data []byte) (path string, ok bool) {
	if m := plistBinary.FindSubmatch(data); m != nil {
		path = html.UnescapeString(string(m[1]))
		return path, path != ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, found := strings.CutPrefix(line, "ExecStart="); found {
			path = firstWord(rest)
			return path, path != ""
		}
	}
	return "", false
}

// firstWord is the first word of an ExecStart value, undoing systemdQuote and systemdEscape.
func firstWord(s string) string {
	var word string
	if rest, quoted := strings.CutPrefix(s, `"`); quoted {
		word, _, _ = strings.Cut(strings.ReplaceAll(rest, `\"`, "\x00"), `"`)
		word = strings.ReplaceAll(word, "\x00", `"`)
	} else {
		word, _, _ = strings.Cut(s, " ")
	}
	return strings.NewReplacer("%%", "%", "$$", "$").Replace(word)
}
