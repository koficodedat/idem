package service

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/koficodedat/idem/internal/hub/paths"
)

// SystemdUnit is the systemd user unit for the hub. Not exercised on Linux in slice 1 beyond this file's content.
func SystemdUnit(o FileOptions) ([]byte, error) {
	if !filepath.IsAbs(o.Binary) {
		return nil, errors.New("the hub binary path must be absolute, got " + o.Binary)
	}
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=idem hub: runs the CI gate of your repos on this machine\n\n[Service]\n")
	b.WriteString("ExecStart=" + systemdQuote(o.Binary) + " hub run\n")
	b.WriteString("Restart=always\n")
	b.WriteString("Environment=PATH=/usr/local/bin:/usr/bin:/bin\n")
	if o.StateDir != "" {
		b.WriteString("Environment=" + systemdQuoteAlways(paths.EnvStateDir+"="+o.StateDir) + "\n")
	}
	if o.ConfigDir != "" {
		b.WriteString("Environment=" + systemdQuoteAlways(paths.EnvConfigDir+"="+o.ConfigDir) + "\n")
	}
	b.WriteString("StandardOutput=append:" + o.LogPath + "\n")
	b.WriteString("StandardError=append:" + o.LogPath + "\n\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String()), nil
}

// systemdEscape doubles the characters systemd would expand: % is a specifier and $ a variable.
func systemdEscape(s string) string {
	return strings.NewReplacer("%", "%%", "$", "$$").Replace(s)
}

// systemdQuote escapes a word of ExecStart and quotes it when it holds a space.
func systemdQuote(s string) string {
	s = systemdEscape(s)
	if !strings.ContainsAny(s, " \t") {
		return s
	}
	return systemdQuoteAlways(s)
}

// systemdQuoteAlways wraps the whole word in double quotes, so a space does not split it. Use it for an Environment
// assignment (the quotes go around NAME=value, not around the value).
func systemdQuoteAlways(s string) string {
	return `"` + strings.ReplaceAll(systemdEscape(s), `"`, `\"`) + `"`
}
