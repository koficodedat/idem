package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"path/filepath"

	"github.com/koficodedat/idem/internal/hub/paths"
)

// LaunchPath is the PATH the agent runs with. launchd's own is only /usr/bin:/bin:/usr/sbin:/sbin, which has neither
// idem, gh nor docker (plan 18).
const LaunchPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

func esc(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// Plist is the launchd agent file for the hub: `idem hub run`, kept alive, started at load, as a Standard process
// (Background would throttle the docker children).
func Plist(o FileOptions) ([]byte, error) {
	if !filepath.IsAbs(o.Binary) {
		return nil, errors.New("the hub binary path must be absolute, got " + o.Binary)
	}
	var b bytes.Buffer
	w := func(s string) { b.WriteString(s) }
	w(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + paths.Label + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + esc(o.Binary) + `</string>
		<string>hub</string>
		<string>run</string>
	</array>
	<key>KeepAlive</key>
	<true/>
	<key>RunAtLoad</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>30</integer>
	<key>ProcessType</key>
	<string>Standard</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>` + LaunchPath + `</string>
`)
	if o.StateDir != "" {
		w("\t\t<key>" + paths.EnvStateDir + "</key>\n\t\t<string>" + esc(o.StateDir) + "</string>\n")
	}
	if o.ConfigDir != "" {
		w("\t\t<key>" + paths.EnvConfigDir + "</key>\n\t\t<string>" + esc(o.ConfigDir) + "</string>\n")
	}
	w(`	</dict>
	<key>StandardOutPath</key>
	<string>` + esc(o.LogPath) + `</string>
	<key>StandardErrorPath</key>
	<string>` + esc(o.LogPath) + `</string>
</dict>
</plist>
`)
	return b.Bytes(), nil
}
