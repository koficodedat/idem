package git

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrSubmodule is returned for trees with gitlinks (design: submodules are a non-goal).
var ErrSubmodule = errors.New("submodules are not supported")

type treeEntry struct {
	mode, kind, oid, path string
}

// WriteTreeTar writes exactly the commit's tree to w as a tar: file modes and symlinks kept, nothing from
// .gitattributes applied (unlike `git archive`, which honours export-ignore and export-subst; design §4.3).
// Timestamps are zero and owners root, so the same tree always gives the same bytes.
func (r *Repo) WriteTreeTar(sha string, w io.Writer) error {
	if !objectID.MatchString(sha) {
		return fmt.Errorf("not a full object id: %q", sha)
	}
	list, err := r.Run("ls-tree", "-r", "-z", "--full-tree", "--end-of-options", sha)
	if err != nil {
		return err
	}
	var entries []treeEntry
	for _, rec := range strings.Split(list, "\x00") {
		if rec == "" {
			continue
		}
		meta, p, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return fmt.Errorf("git ls-tree: unexpected entry %q", rec)
		}
		if f[1] == "commit" {
			return fmt.Errorf("%s: %w", p, ErrSubmodule)
		}
		if err := checkPath(p); err != nil {
			return err
		}
		entries = append(entries, treeEntry{mode: f[0], kind: f[1], oid: f[2], path: p})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].path < entries[j].path })
	if err := checkEntries(entries); err != nil {
		return err
	}

	cmd := r.Command("cat-file", "--batch")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	// Feed object ids in the background; cat-file answers in order.
	go func() {
		bw := bufio.NewWriter(stdin)
		for _, e := range entries {
			fmt.Fprintln(bw, e.oid)
		}
		bw.Flush()
		stdin.Close()
	}()

	tw := tar.NewWriter(w)
	out := bufio.NewReader(stdout)
	dirs := map[string]bool{}
	epoch := time.Unix(0, 0).UTC()
	werr := func() error {
		for _, e := range entries {
			if err := writeParents(tw, dirs, e.path, epoch); err != nil {
				return err
			}
			header, err := out.ReadString('\n')
			if err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
			hf := strings.Fields(header)
			if len(hf) != 3 || hf[0] != e.oid {
				return fmt.Errorf("git cat-file: unexpected header %q for %s", strings.TrimSpace(header), e.path)
			}
			size, err := strconv.ParseInt(hf[2], 10, 64)
			if err != nil {
				return err
			}
			h := &tar.Header{Name: e.path, ModTime: epoch, Format: tar.FormatPAX}
			switch e.mode {
			case "100644":
				h.Typeflag, h.Mode, h.Size = tar.TypeReg, 0o644, size
			case "100755":
				h.Typeflag, h.Mode, h.Size = tar.TypeReg, 0o755, size
			case "120000":
				target := make([]byte, size)
				if _, err := io.ReadFull(out, target); err != nil {
					return err
				}
				if err := checkLink(e.path, string(target)); err != nil {
					return err
				}
				h.Typeflag, h.Mode, h.Linkname = tar.TypeSymlink, 0o777, string(target)
			default:
				return fmt.Errorf("%s: unsupported git mode %s", e.path, e.mode)
			}
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			if h.Typeflag == tar.TypeReg {
				if _, err := io.CopyN(tw, out, size); err != nil {
					return err
				}
			}
			if _, err := out.ReadByte(); err != nil { // the newline after each object
				return err
			}
		}
		return tw.Close()
	}()
	if werr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return werr
	}
	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("git cat-file: %s", msg)
	}
	return nil
}

var objectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// ErrUnsafePath is returned for tree paths or symlinks that could escape the workspace or plant a .git.
var ErrUnsafePath = errors.New("unsafe path in tree")

// checkPath refuses paths git itself would refuse on checkout: empty, ".", ".." or ".git" components (a
// fetched commit can carry such a tree, since git doesn't fsck incoming objects by default).
func checkPath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") {
		return fmt.Errorf("%w: %q", ErrUnsafePath, p)
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." || strings.EqualFold(c, ".git") {
			return fmt.Errorf("%w: %q", ErrUnsafePath, p)
		}
	}
	return nil
}

// checkEntries refuses duplicate paths and paths below a symlink (extraction would follow the link).
func checkEntries(entries []treeEntry) error {
	links := map[string]bool{}
	for i, e := range entries {
		if i > 0 && entries[i-1].path == e.path {
			return fmt.Errorf("%w: %q appears twice", ErrUnsafePath, e.path)
		}
		if e.mode == "120000" {
			links[e.path] = true
		}
	}
	for _, e := range entries {
		for dir := path.Dir(e.path); dir != "."; dir = path.Dir(dir) {
			if links[dir] {
				return fmt.Errorf("%w: %q is inside symlink %q", ErrUnsafePath, e.path, dir)
			}
		}
	}
	return nil
}

// checkLink refuses absolute symlinks and ones that resolve outside the tree.
func checkLink(p, target string) error {
	resolved := path.Clean(path.Join(path.Dir(p), target))
	if path.IsAbs(target) || resolved == ".." || strings.HasPrefix(resolved, "../") {
		return fmt.Errorf("%w: symlink %q points outside the tree (%q)", ErrUnsafePath, p, target)
	}
	return nil
}

func writeParents(tw *tar.Writer, seen map[string]bool, p string, epoch time.Time) error {
	dir := path.Dir(p)
	if dir == "." || seen[dir] {
		return nil
	}
	if err := writeParents(tw, seen, dir, epoch); err != nil {
		return err
	}
	seen[dir] = true
	return tw.WriteHeader(&tar.Header{Name: dir + "/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: epoch, Format: tar.FormatPAX})
}
