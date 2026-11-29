// Package imageinputs computes the image inputs hash (design §8): what the gate image is built from.
package imageinputs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/koficodedat/idem/internal/config"
)

// Lockfile is the pnpm lockfile path, relative to the repository root.
const Lockfile = "pnpm-lock.yaml"

// Hash returns "sha256:<hex>" over the declared inputs read from root (the repository tree).
//
// Canonical form: one entry per input, sorted, joined by "\n", then hashed:
//
//	file <path>\n<sha256 hex of the file's bytes>
//	package.json <field>\n<the field's value as compact JSON>
//	lockfile <package>\n<resolved version, peer suffix removed>
//
// Anything missing is an error: a hash over an absent input would silently vouch for nothing.
func Hash(root fs.FS, in config.Inputs) (string, error) {
	if len(in.Files)+len(in.PackageJSON)+len(in.LockfilePackages) == 0 {
		return "", fmt.Errorf("image.inputs: no inputs declared")
	}
	var entries []string
	for _, p := range in.Files {
		if err := notSymlink(root, p); err != nil {
			return "", fmt.Errorf("image.inputs.files: %w", err)
		}
		b, err := fs.ReadFile(root, p)
		if err != nil {
			return "", fmt.Errorf("image.inputs.files: %w", err)
		}
		sum := sha256.Sum256(b)
		entries = append(entries, "file "+p+"\n"+hex.EncodeToString(sum[:]))
	}
	if len(in.PackageJSON) > 0 {
		b, err := fs.ReadFile(root, "package.json")
		if err != nil {
			return "", fmt.Errorf("image.inputs.package-json: %w", err)
		}
		var pkg map[string]json.RawMessage
		if err := json.Unmarshal(b, &pkg); err != nil {
			return "", fmt.Errorf("package.json: %w", err)
		}
		for _, f := range in.PackageJSON {
			v, ok := pkg[f]
			if !ok {
				return "", fmt.Errorf("image.inputs.package-json: package.json has no %q", f)
			}
			compact, err := compactJSON(v)
			if err != nil {
				return "", fmt.Errorf("package.json %s: %w", f, err)
			}
			entries = append(entries, "package.json "+f+"\n"+compact)
		}
	}
	if len(in.LockfilePackages) > 0 {
		b, err := fs.ReadFile(root, Lockfile)
		if err != nil {
			return "", fmt.Errorf("image.inputs.lockfile-packages: %w", err)
		}
		for _, name := range in.LockfilePackages {
			v, err := RootVersion(b, name)
			if err != nil {
				return "", err
			}
			entries = append(entries, "lockfile "+name+"\n"+v)
		}
	}
	sort.Strings(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// notSymlink refuses a symlinked input on file systems that can tell (os.DirFS can; the git tree reader refuses
// symlinks itself), so a checkout and the commit's tree hash the same inputs or both fail.
func notSymlink(root fs.FS, p string) error {
	if _, ok := root.(fs.ReadLinkFS); !ok {
		return nil
	}
	info, err := fs.Lstat(root, p)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink; list the file it points to instead", p)
	}
	return nil
}

func compactJSON(raw json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // numbers keep their exact text: 9007199254740993 must not round to ...992
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	out, err := json.Marshal(v) // map keys sorted: formatting changes don't change the hash
	return string(out), err
}
