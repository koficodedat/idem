package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/imageinputs"
	"github.com/koficodedat/idem/internal/initcmd"
	"github.com/koficodedat/idem/internal/runner"
)

// GateImageRef is the gate image this machine's platform runs for sha, as name@digest (design §4.2). It reads the
// config at sha and asks Docker for its platform; it pulls nothing.
func (a *App) GateImageRef(ctx context.Context, sha string) (string, error) {
	c, err := a.Config(sha)
	if err != nil {
		return "", err
	}
	if !c.Image.Pinned() {
		return "", fmt.Errorf("%w: run `idem image bump`", runner.ErrNotPinned)
	}
	platform, err := a.Docker.ServerPlatform(ctx)
	if err != nil {
		return "", err
	}
	return ImageRefFor(c, platform)
}

// ImageRefFor is the gate image config pins for platform, as name@digest. Pure: for a caller that has already asked
// Docker for the platform and would not ask twice.
func ImageRefFor(c *config.Config, platform string) (string, error) {
	digest, ok := c.Image.Platforms[platform]
	if !ok {
		return "", fmt.Errorf("this machine runs %s; .idem.yml pins no image for it", platform)
	}
	return c.Image.Ref + "@" + digest, nil
}

// PullImage pulls the gate image this machine's platform runs (design §4.2).
func (a *App) PullImage(ctx context.Context, sha string, progress io.Writer) (string, error) {
	ref, err := a.GateImageRef(ctx, sha)
	if err != nil {
		return "", err
	}
	if a.Docker.HasImage(ctx, ref) {
		return ref, nil
	}
	return ref, a.Docker.Pull(ctx, ref, progress)
}

// IndexInfo is a multi-arch image index as the registry has it.
type IndexInfo struct {
	Digest    string            // sha256 of the index bytes
	Platforms map[string]string // linux/arm64 -> sha256:...
}

// InspectIndex reads an image index from the registry with `docker buildx imagetools inspect --raw`.
func InspectIndex(ctx context.Context, ref string) (*IndexInfo, error) {
	out, err := exec.CommandContext(ctx, "docker", "buildx", "imagetools", "inspect", "--raw", ref).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("inspecting %s: %s", ref, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("inspecting %s: %w", ref, err)
	}
	sum := sha256.Sum256(out)
	var idx struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(out, &idx); err != nil || len(idx.Manifests) == 0 {
		return nil, fmt.Errorf("%s is not a multi-platform image index", ref)
	}
	info := &IndexInfo{Digest: "sha256:" + hex.EncodeToString(sum[:]), Platforms: map[string]string{}}
	for _, m := range idx.Manifests {
		p := m.Platform.OS + "/" + m.Platform.Architecture
		if p != "linux/amd64" && p != "linux/arm64" {
			continue // attestation manifests ("unknown/unknown") and other platforms
		}
		if !digestRe.MatchString(m.Digest) {
			return nil, fmt.Errorf("%s: manifest digest %q for %s is not sha256:<64 hex>", ref, m.Digest, p)
		}
		info.Platforms[p] = m.Digest
	}
	if len(info.Platforms) == 0 {
		return nil, fmt.Errorf("%s has no linux/amd64 or linux/arm64 image", ref)
	}
	return info, nil
}

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// RemoteLabel reads one label of a single-platform image from the registry, without pulling it.
func RemoteLabel(ctx context.Context, ref, key string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "buildx", "imagetools", "inspect", ref, "--format", "{{json .Image.Config.Labels}}").Output()
	if err != nil {
		return "", fmt.Errorf("reading the labels of %s: %w", ref, err)
	}
	var labels map[string]string
	if err := json.Unmarshal(out, &labels); err != nil {
		return "", fmt.Errorf("reading the labels of %s: %w", ref, err)
	}
	return labels[key], nil
}

// Bump finds the image built for the working tree's image inputs (tag inputs-<hash>, or pr-<n>-<hash> on a PR),
// checks its dev.idem.inputs label, and rewrites the image block of .idem.yml (design §8).
func (a *App) Bump(ctx context.Context, pr int, tagOverride string, progress io.Writer) (string, error) {
	path := a.Repo.Dir + "/" + config.FileName
	c, err := LoadConfig(path, a.Version)
	if err != nil {
		return "", err
	}
	if err := initcmd.CheckDockerfile(os.DirFS(a.Repo.Dir)); err != nil {
		return "", err
	}
	hash, err := imageinputs.Hash(os.DirFS(a.Repo.Dir), c.Image.Inputs)
	if err != nil {
		return "", err
	}
	tag := "inputs-" + strings.TrimPrefix(hash, "sha256:")
	if pr > 0 {
		tag = fmt.Sprintf("pr-%d-%s", pr, strings.TrimPrefix(hash, "sha256:"))
	}
	if tagOverride != "" {
		if !strings.HasSuffix(tagOverride, strings.TrimPrefix(hash, "sha256:")) {
			return "", fmt.Errorf("tag %s is not for this tree's image inputs %s", tagOverride, hash)
		}
		tag = tagOverride
	}
	ref := c.Image.Ref + ":" + tag
	info, err := InspectIndex(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("%w (has the image workflow built %s yet?)", err, tag)
	}
	// Every platform that gets pinned must name these inputs, not only this machine's.
	for p, d := range info.Platforms {
		label, err := RemoteLabel(ctx, c.Image.Ref+"@"+d, runner.LabelInputs)
		if err != nil {
			return "", err
		}
		if label != hash {
			return "", fmt.Errorf("%s (%s) was built for inputs %q, not this tree's %s: refusing to pin it", ref, p, label, hash)
		}
	}
	_ = progress
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	updated, err := rewriteImage(string(data), hash, info)
	if err != nil {
		return "", err
	}
	if _, err := config.Parse([]byte(updated)); err != nil {
		return "", fmt.Errorf("the updated %s would not parse: %w", config.FileName, err)
	}
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		return "", err
	}
	return ref, nil
}

// rewriteImage replaces inputs-hash, index and platforms inside the top-level block-style `image:` section,
// keeping every other line (and comment) as it was. Line-based: the section is the lines after `image:` that are
// indented or blank.
func rewriteImage(doc, hash string, info *IndexInfo) (string, error) {
	lines := strings.SplitAfter(doc, "\n")
	start := -1
	for i, l := range lines {
		code, _, _ := strings.Cut(l, "#")
		if strings.TrimRight(code, " \t\r\n") == "image:" {
			start = i
			break
		}
	}
	if start < 0 {
		return "", fmt.Errorf("%s has no block-style image: section to update", config.FileName)
	}
	end := start + 1
	for end < len(lines) {
		t := strings.TrimRight(lines[end], "\r\n")
		if t != "" && t[0] != ' ' && t[0] != '\t' {
			break
		}
		end++
	}
	indentOf := func(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }
	keyOf := func(l string) string {
		k, _, _ := strings.Cut(strings.TrimSpace(l), ":")
		return k
	}
	indent := "  "
	for _, l := range lines[start+1 : end] {
		if keyOf(l) == "ref" {
			indent = l[:indentOf(l)]
		}
	}
	var block []string
	skipDeeper := -1 // dropping the old platforms entries: lines indented deeper than this
	for _, l := range lines[start+1 : end] {
		if skipDeeper >= 0 {
			if strings.TrimSpace(l) == "" || indentOf(l) > skipDeeper {
				continue
			}
			skipDeeper = -1
		}
		switch keyOf(l) {
		case "inputs-hash", "index":
			continue
		case "platforms":
			skipDeeper = indentOf(l)
			continue
		}
		block = append(block, l)
	}
	for len(block) > 0 && strings.TrimSpace(block[len(block)-1]) == "" {
		block = block[:len(block)-1]
	}
	if len(block) > 0 && !strings.HasSuffix(block[len(block)-1], "\n") {
		block[len(block)-1] += "\n"
	}
	block = append(block, indent+"inputs-hash: "+hash+"\n", indent+"index: "+info.Digest+"\n", indent+"platforms:\n")
	for _, p := range []string{"linux/amd64", "linux/arm64"} {
		if d, ok := info.Platforms[p]; ok {
			block = append(block, indent+"  "+p+": "+d+"\n")
		}
	}
	tail := lines[end:]
	if len(tail) > 0 {
		block = append(block, "\n")
	}
	return strings.Join(lines[:start+1], "") + strings.Join(block, "") + strings.Join(tail, ""), nil
}
