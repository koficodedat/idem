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
		b.WriteString("Environment=" + paths.EnvStateDir + "=" + o.StateDir + "\n")
	}
	b.WriteString("StandardOutput=append:" + o.LogPath + "\n")
	b.WriteString("StandardError=append:" + o.LogPath + "\n\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String()), nil
}

// systemdQuote quotes a word of ExecStart when it holds a space.
func systemdQuote(s string) string {
	if !strings.ContainsAny(s, " \t") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}
