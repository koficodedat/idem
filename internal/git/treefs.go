package git

import (
	"bytes"
	"errors"
	"io/fs"
	"path"
	"strings"
	"time"
)

// TreeFS is a read-only fs.FS over a commit's tree: files read as committed, whatever the working directory
// holds. It implements fs.ReadFileFS; directories can't be listed (idem only reads named files).
func (r *Repo) TreeFS(sha string) fs.FS { return treeFS{r: r, sha: sha} }

// ErrSymlink: a symlink where a file is expected (image inputs name real files, read the same way everywhere).
var ErrSymlink = errors.New("is a symlink; list the file it points to instead")

type treeFS struct {
	r   *Repo
	sha string
}

func (t treeFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) || name == "." {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	if !objectID.MatchString(t.sha) {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	entry, err := t.r.Run("ls-tree", "--full-tree", "--end-of-options", t.sha, "--", name)
	if err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: err}
	}
	mode, _, _ := strings.Cut(entry, " ")
	switch {
	case entry == "":
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	case mode == "120000":
		return nil, &fs.PathError{Op: "read", Path: name, Err: ErrSymlink}
	case mode != "100644" && mode != "100755":
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	cmd := t.r.Command("cat-file", "blob", t.sha+":"+name)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: err}
	}
	return out.Bytes(), nil
}

func (t treeFS) Open(name string) (fs.File, error) {
	b, err := t.ReadFile(name)
	if err != nil {
		return nil, err
	}
	return &memFile{name: path.Base(name), r: bytes.NewReader(b), size: int64(len(b))}, nil
}

type memFile struct {
	name string
	r    *bytes.Reader
	size int64
}

func (f *memFile) Stat() (fs.FileInfo, error) { return f, nil }
func (f *memFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *memFile) Close() error               { return nil }
func (f *memFile) Name() string               { return f.name }
func (f *memFile) Size() int64                { return f.size }
func (f *memFile) Mode() fs.FileMode          { return 0o444 }
func (f *memFile) ModTime() time.Time         { return time.Time{} }
func (f *memFile) IsDir() bool                { return false }
func (f *memFile) Sys() any                   { return nil }
