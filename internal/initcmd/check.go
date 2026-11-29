package initcmd

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"github.com/koficodedat/idem/internal/imageinputs"
)

var (
	fromNodeRe   = regexp.MustCompile(`(?m)^FROM node:(\d+\.\d+\.\d+)-bookworm@sha256:[0-9a-f]{64}\s*$`)
	argPMRe      = regexp.MustCompile(`(?m)^ARG PACKAGE_MANAGER=(\S+)\s*$`)
	argPWRe      = regexp.MustCompile(`(?m)^ARG PLAYWRIGHT_VERSION=(\S+)\s*$`)
	initMarkerRe = regexp.MustCompile(`(?m)^# The gate image for idem`)
)

// CheckDockerfile verifies that an init-written .idem/Dockerfile still bakes the versions the repo declares:
// node from .nvmrc, pnpm from packageManager, Playwright from the lockfile. Otherwise an image built from it
// would carry a new inputs hash while running old tools. A Dockerfile init didn't write is left to its owner.
func CheckDockerfile(root fs.FS) error {
	df, err := fs.ReadFile(root, ".idem/Dockerfile")
	if err != nil {
		return err
	}
	if !initMarkerRe.Match(df) {
		return nil
	}
	var problems []string
	nvmrc, err := fs.ReadFile(root, ".nvmrc")
	if err != nil {
		return err
	}
	want := strings.TrimPrefix(strings.TrimSpace(string(nvmrc)), "v")
	if m := fromNodeRe.FindSubmatch(df); m == nil || string(m[1]) != want {
		got := "(no FROM node:<x.y.z>-bookworm@sha256:… line)"
		if m != nil {
			got = string(m[1])
		}
		problems = append(problems, fmt.Sprintf("Node: .nvmrc says %s, the Dockerfile builds %s", want, got))
	}
	pkgData, err := fs.ReadFile(root, "package.json")
	if err != nil {
		return err
	}
	var pkg struct {
		PackageManager string `json:"packageManager"`
	}
	if err := json.Unmarshal(pkgData, &pkg); err != nil {
		return fmt.Errorf("package.json: %w", err)
	}
	if m := argPMRe.FindSubmatch(df); m == nil || string(m[1]) != pkg.PackageManager {
		problems = append(problems, fmt.Sprintf("pnpm: packageManager says %s, the Dockerfile warms up %s", pkg.PackageManager, matchOr(m)))
	}
	lock, _ := fs.ReadFile(root, imageinputs.Lockfile)
	pw, pwErr := imageinputs.RootVersion(lock, "@playwright/test")
	m := argPWRe.FindSubmatch(df)
	switch {
	case pwErr == nil && (m == nil || string(m[1]) != pw):
		problems = append(problems, fmt.Sprintf("Playwright: the lockfile resolves %s, the Dockerfile installs browsers for %s", pw, matchOr(m)))
	case pwErr != nil && m != nil:
		problems = append(problems, "Playwright: the Dockerfile installs browsers but the lockfile has no @playwright/test")
	}
	if len(problems) > 0 {
		return fmt.Errorf(".idem/Dockerfile doesn't match the repo: %s. Update it (idem init --force rewrites it), then push", strings.Join(problems, "; "))
	}
	return nil
}

func matchOr(m [][]byte) string {
	if m == nil {
		return "(none)"
	}
	return string(m[1])
}
