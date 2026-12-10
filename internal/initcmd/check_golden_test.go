package initcmd

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// The messages `idem image check` and `idem image bump` give for an init-written Dockerfile that no longer
// matches the repo. They are pinned word for word: adopters read them, and a profile refactor must not change them.
func TestCheckDockerfileMessages(t *testing.T) {
	df, err := os.ReadFile("testdata/golden/pnpm-playwright-flags/.idem/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	const (
		head = ".idem/Dockerfile doesn't match the repo: "
		tail = ". Update it (idem init --force rewrites it), then push"
	)
	tree := func(edit func(fstest.MapFS)) fstest.MapFS {
		m := fstest.MapFS{
			".idem/Dockerfile": {Data: df},
			".nvmrc":           {Data: []byte("24.19.0\n")},
			"package.json":     {Data: []byte(`{"packageManager":"pnpm@12.18.0"}`)},
			"pnpm-lock.yaml":   {Data: []byte(lockWithPlaywright)},
		}
		if edit != nil {
			edit(m)
		}
		return m
	}
	noMarker := "# syntax=docker/dockerfile:1\nFROM something\n"
	markerOnly := "# The gate image for idem\n"
	for name, tc := range map[string]struct {
		edit func(fstest.MapFS)
		want string // "" means no error; otherwise the problems between head and tail, or a full error if it has no head
	}{
		"matches": {nil, ""},
		"v prefix in .nvmrc is fine": {func(m fstest.MapFS) {
			m[".nvmrc"] = &fstest.MapFile{Data: []byte("v24.19.0\n")}
		}, ""},
		"node bumped": {func(m fstest.MapFS) {
			m[".nvmrc"] = &fstest.MapFile{Data: []byte("22.1.0\n")}
		}, head + "Node: .nvmrc says 22.1.0, the Dockerfile builds 24.19.0" + tail},
		"pnpm bumped": {func(m fstest.MapFS) {
			m["package.json"] = &fstest.MapFile{Data: []byte(`{"packageManager":"pnpm@12.19.0"}`)}
		}, head + "pnpm: packageManager says pnpm@12.19.0, the Dockerfile warms up pnpm@12.18.0" + tail},
		"playwright bumped": {func(m fstest.MapFS) {
			m["pnpm-lock.yaml"] = &fstest.MapFile{Data: []byte(strings.Replace(lockWithPlaywright, "version: 1.65.1", "version: 1.66.0", 1))}
		}, head + "Playwright: the lockfile resolves 1.66.0, the Dockerfile installs browsers for 1.65.1" + tail},
		"playwright removed": {func(m fstest.MapFS) {
			m["pnpm-lock.yaml"] = &fstest.MapFile{Data: []byte("lockfileVersion: '9.0'\n")}
		}, head + "Playwright: the Dockerfile installs browsers but the lockfile has no @playwright/test" + tail},
		"playwright added": {func(m fstest.MapFS) {
			m[".idem/Dockerfile"] = &fstest.MapFile{Data: []byte(strings.Replace(string(df), "ARG PLAYWRIGHT_VERSION=1.65.1\n", "", 1))}
		}, head + "Playwright: the lockfile resolves 1.65.1, the Dockerfile installs browsers for (none)" + tail},
		"every problem at once": {func(m fstest.MapFS) {
			m[".idem/Dockerfile"] = &fstest.MapFile{Data: []byte(markerOnly)}
		}, head + "Node: .nvmrc says 24.19.0, the Dockerfile builds (no FROM node:<x.y.z>-bookworm@sha256:… line)" +
			"; pnpm: packageManager says pnpm@12.18.0, the Dockerfile warms up (none)" +
			"; Playwright: the lockfile resolves 1.65.1, the Dockerfile installs browsers for (none)" + tail},
		"base image not pinned by digest": {func(m fstest.MapFS) {
			m[".idem/Dockerfile"] = &fstest.MapFile{Data: []byte(strings.Replace(string(df), "-bookworm@sha256:", "-bookworm@sha1:", 1))}
		}, head + "Node: .nvmrc says 24.19.0, the Dockerfile builds (no FROM node:<x.y.z>-bookworm@sha256:… line)" + tail},
		"a hand-written Dockerfile is its owner's": {func(m fstest.MapFS) {
			m[".idem/Dockerfile"] = &fstest.MapFile{Data: []byte(noMarker)}
			delete(m, ".nvmrc")
		}, ""},
		"no Dockerfile": {func(m fstest.MapFS) {
			delete(m, ".idem/Dockerfile")
		}, "open .idem/Dockerfile: file does not exist"},
		"no .nvmrc": {func(m fstest.MapFS) {
			delete(m, ".nvmrc")
		}, "open .nvmrc: file does not exist"},
		"no package.json": {func(m fstest.MapFS) {
			delete(m, "package.json")
		}, "open package.json: file does not exist"},
		"broken package.json": {func(m fstest.MapFS) {
			m["package.json"] = &fstest.MapFile{Data: []byte("{")}
		}, "package.json: unexpected end of JSON input"},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckDockerfile(tree(tc.edit))
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.want != "" && err == nil:
				t.Errorf("no error, want %q", tc.want)
			case tc.want != "" && err.Error() != tc.want:
				t.Errorf("error\n  got:  %s\n  want: %s", err, tc.want)
			}
		})
	}
}
