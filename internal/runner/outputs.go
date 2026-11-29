package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Output checksums (design §6.2). For each listed path, every regular file and symlink below it, sorted by path
// (bytewise), contributes one line:
//
//	f <permission bits, octal> <sha256 of the bytes> <path>
//	l <link target> <path>
//
// and the path's checksum is "sha256:" + sha256 of those lines, each ending in "\n". Paths are relative to the
// workspace root. Timestamps and owners are ignored. A path that doesn't exist is reported as "missing".
// OutputsScript computes this with POSIX tools inside the job's image; hashOutputsNative computes the same in Go.

func trimOutput(p string) string { return strings.TrimRight(filepath.ToSlash(p), "/") }

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// OutputsScript is the shell script that prints "<output> sha256:<hex>" or "<output> missing" per output. Every
// command's failure fails the script (no partial listing is ever hashed), and a file name with a newline is
// refused, since the line format can't represent it.
func OutputsScript(outputs []string) string {
	var b strings.Builder
	b.WriteString(outputsPrelude)
	for _, o := range outputs {
		b.WriteString(strings.NewReplacer("@P@", shQuote(trimOutput(o)), "@O@", shQuote(o)).Replace(outputsBody))
	}
	return b.String()
}

const outputsPrelude = `cd /work || exit 3
nl=$(printf '\n_'); nl=${nl%_}
`

const outputsBody = `if [ ! -e @P@ ] && [ ! -L @P@ ]; then echo @O@" missing"; else
if [ -n "$(find @P@ -name "*$nl*" | head -c 1)" ]; then echo "idem: a file name under "@O@" contains a newline" >&2; exit 4; fi
find @P@ \( -type f -o -type l \) > /tmp/idem-list || exit 3
LC_ALL=C sort /tmp/idem-list > /tmp/idem-sorted || exit 3
while IFS= read -r f; do
  if [ -L "$f" ]; then t=$(readlink "$f") || exit 3; printf 'l %s %s\n' "$t" "$f"
  else m=$(stat -c %a "$f") || exit 3; h=$(sha256sum < "$f") || exit 3; printf 'f %s %s %s\n' "$m" "${h%% *}" "$f"; fi
done < /tmp/idem-sorted > /tmp/idem-lines || exit 3
h=$(sha256sum < /tmp/idem-lines) || exit 3; echo @O@" sha256:${h%% *}"; fi
`

// ParseOutputs reads OutputsScript's output back into output → checksum.
func ParseOutputs(out string, outputs []string) (map[string]string, error) {
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			continue
		}
		got[line[:i]] = line[i+1:]
	}
	res := map[string]string{}
	for _, o := range outputs {
		v, ok := got[o]
		if !ok {
			return nil, fmt.Errorf("no checksum for output %s in %q", o, out)
		}
		res[o] = v
	}
	return res, nil
}

// hashOutputsNative computes the same checksums from the host checkout at root.
func hashOutputsNative(root string, outputs []string) (map[string]string, error) {
	res := map[string]string{}
	for _, o := range outputs {
		rel := trimOutput(o)
		top := filepath.Join(root, rel)
		if _, err := os.Lstat(top); os.IsNotExist(err) {
			res[o] = "missing"
			continue
		}
		type entry struct{ path, line string }
		var lines []entry
		err := filepath.Walk(top, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			r, _ := filepath.Rel(root, path)
			r = filepath.ToSlash(r)
			if strings.Contains(r, "\n") {
				return fmt.Errorf("a file name under %s contains a newline", o)
			}
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				lines = append(lines, entry{r, "l " + target + " " + r})
			case info.Mode().IsRegular():
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				h := sha256.New()
				_, err = io.Copy(h, f)
				f.Close()
				if err != nil {
					return err
				}
				lines = append(lines, entry{r, fmt.Sprintf("f %o %s %s", unixMode(info.Mode()), hex.EncodeToString(h.Sum(nil)), r)})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		sort.Slice(lines, func(i, j int) bool { return lines[i].path < lines[j].path })
		h := sha256.New()
		for _, l := range lines {
			io.WriteString(h, l.line+"\n")
		}
		res[o] = "sha256:" + hex.EncodeToString(h.Sum(nil))
	}
	return res, nil
}

// unixMode is the permission bits as `stat -c %a` prints them, setuid/setgid/sticky included.
func unixMode(m os.FileMode) uint32 {
	bits := uint32(m.Perm())
	if m&os.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if m&os.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if m&os.ModeSticky != 0 {
		bits |= 0o1000
	}
	return bits
}

func sortStrings(s []string) []string {
	sort.Strings(s)
	return s
}
