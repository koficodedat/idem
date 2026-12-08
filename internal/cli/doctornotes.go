package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/koficodedat/idem/internal/config"
)

// keysMinimum is the idem version that introduced the `heavy:` and `hang:` job keys (design §4.8, §5).
const keysMinimum = "0.4.0"

// minimumNote is the doctor's note when a job sets `heavy:` or `hang:` but the config's `idem:` minimum is below
// 0.4.0 (or missing). This idem reads the keys, so nothing fails here; an older idem rejects them with "field … not
// found" and no upgrade message, and a stale minimum hides that from `idem verify` and from other machines.
func minimumNote(cfg *config.Config) string {
	if cfg.Idem != "" && semver.Compare("v"+cfg.Idem, "v"+keysMinimum) >= 0 {
		return ""
	}
	var names, keys []string
	var heavy, hang bool
	for _, name := range cfg.JobOrder {
		j := cfg.Jobs[name]
		if j == nil || (j.Heavy == nil && j.Hang == 0) {
			continue
		}
		names = append(names, name)
		heavy = heavy || j.Heavy != nil
		hang = hang || j.Hang != 0
	}
	if len(names) == 0 {
		return ""
	}
	if heavy {
		keys = append(keys, "heavy:")
	}
	if hang {
		keys = append(keys, "hang:")
	}
	subject, verb, need := "job "+names[0], "sets", "needs"
	if len(names) > 1 {
		subject, verb, need = "jobs "+strings.Join(names, ", "), "set", "need"
	}
	has := ".idem.yml has no idem: line"
	if cfg.Idem != "" {
		has = ".idem.yml says " + cfg.Idem
	}
	return subject + " " + verb + " " + strings.Join(keys, " and ") + ", which " + need + " idem: " + keysMinimum +
		" or newer; " + has + ": raise idem: to " + keysMinimum
}

// pinRE matches the pin `idem init` writes: koficodedat/idem/setup@<sha> # v0.4.0 (or verify).
var pinRE = regexp.MustCompile(`koficodedat/idem/(?:setup|verify)@[0-9a-f]{40}\s*#\s*v(\d+\.\d+\.\d+)`)

// workflowPinNotes lists the workflows under dir whose idem action pin is older than the config's `idem:` minimum.
// The version comes from the `# vX.Y.Z` comment after the pin, which is what `idem init` writes; resolving a sha to
// a release would take the network, and doctor does not use it for this. A pin without that comment is not checked.
func workflowPinNotes(dir, minimum string) []string {
	if minimum == "" {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(dir, ".github", "workflows", "*.y*ml"))
	var notes []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, m := range pinRE.FindAllStringSubmatch(string(data), -1) {
			if semver.Compare("v"+m[1], "v"+minimum) < 0 {
				notes = append(notes, filepath.Join(".github", "workflows", filepath.Base(f))+" pins the idem action at v"+m[1]+
					", older than the idem: "+minimum+" in .idem.yml: CI would run an idem that rejects keys the config uses; pin the action to actions-v"+minimum+" or newer")
				break
			}
		}
	}
	return notes
}
