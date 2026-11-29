package app

import (
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/config"
)

func TestRewriteImageKeepsEverythingElse(t *testing.T) {
	doc := `version: 1
idem: 0.1.0

image:                          # written by idem image bump
  ref: ghcr.io/o/r-ci
  inputs:
    files: [.idem/Dockerfile, .nvmrc]
  inputs-hash: sha256:` + strings.Repeat("0", 64) + `
  index: sha256:` + strings.Repeat("1", 64) + `
  platforms:
    linux/arm64: sha256:` + strings.Repeat("2", 64) + `

env:
  CI: "1"
jobs:
  a: {steps: [{run: x}]}
`
	info := &IndexInfo{Digest: "sha256:" + strings.Repeat("a", 64), Platforms: map[string]string{
		"linux/amd64": "sha256:" + strings.Repeat("b", 64), "linux/arm64": "sha256:" + strings.Repeat("c", 64)}}
	got, err := rewriteImage(doc, "sha256:"+strings.Repeat("9", 64), info)
	if err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse([]byte(got))
	if err != nil {
		t.Fatalf("%v\n%s", err, got)
	}
	if c.Image.InputsHash != "sha256:"+strings.Repeat("9", 64) || c.Image.Index != info.Digest || len(c.Image.Platforms) != 2 ||
		c.Image.Platforms["linux/arm64"] != info.Platforms["linux/arm64"] || len(c.Image.Inputs.Files) != 2 {
		t.Errorf("image %+v\n%s", c.Image, got)
	}
	for _, keep := range []string{"# written by idem image bump", "env:\n  CI: \"1\"", "idem: 0.1.0"} {
		if !strings.Contains(got, keep) {
			t.Errorf("lost %q:\n%s", keep, got)
		}
	}
	if strings.Contains(got, strings.Repeat("2", 64)) {
		t.Error("old platform digest kept")
	}
}

func TestRewriteImageUnpinned(t *testing.T) {
	doc := "version: 1\nimage:\n  ref: ghcr.io/o/r-ci\n  inputs: {files: [.nvmrc]}\njobs:\n  a: {steps: [{run: x}]}\n"
	info := &IndexInfo{Digest: "sha256:" + strings.Repeat("a", 64), Platforms: map[string]string{"linux/arm64": "sha256:" + strings.Repeat("c", 64)}}
	got, err := rewriteImage(doc, "sha256:"+strings.Repeat("9", 64), info)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := config.Parse([]byte(got)); err != nil || !c.Image.Pinned() {
		t.Fatalf("%v\n%s", err, got)
	}
}
