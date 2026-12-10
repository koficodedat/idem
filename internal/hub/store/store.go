// Package store keeps the hub's state on disk (plan 2.2): one JSON file per run, an append-only event log per run,
// and one file per status that is not yet posted.
//
//	<root>/runs/<run-id>.json
//	<root>/events/<run-id>.jsonl
//	<root>/outbox/<post-id>.json
//	<root>/quarantine/        files that could not be read; kept for a person to look at
//	<root>/hub.lock, hub.pid  the single-instance lock (lock.go)
//
// Directories are 0700 and files 0600. A file is written to a temp file, fsynced, then renamed into place, so a
// reader sees the old file or the new one, never half of one. A run exists once its file is on disk.
//
// The caller picks the root. The hub uses ~/.local/state/idem/hub, and IDEM_STATE_DIR overrides it in the caller;
// tests always pass a scratch directory.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ErrExists is returned by Create when a run with that id is already on disk.
var ErrExists = errors.New("already exists")

const (
	dirRuns       = "runs"
	dirEvents     = "events"
	dirOutbox     = "outbox"
	dirQuarantine = "quarantine"
	tempPrefix    = ".tmp-"
)

// Store is the hub's state directory.
type Store struct {
	root string
}

// Open makes the state directory and its subdirectories (0700) and returns a Store. A directory that exists with
// looser permissions is tightened.
func Open(root string) (*Store, error) {
	for _, d := range []string{"", dirRuns, dirEvents, dirOutbox, dirQuarantine} {
		p := filepath.Join(root, d)
		if err := os.MkdirAll(p, 0o700); err != nil {
			return nil, err
		}
		if err := os.Chmod(p, 0o700); err != nil {
			return nil, err
		}
	}
	return &Store{root: root}, nil
}

// Root is the state directory.
func (s *Store) Root() string { return s.root }

func (s *Store) path(dir, name string) string { return filepath.Join(s.root, dir, name) }

// validName reports whether name is safe to use as a file name under the state directory.
func validName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return false
	}
	for _, c := range name {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

// writeJSON writes v to dir/name atomically. With exclusive it fails with ErrExists instead of replacing a file.
func (s *Store) writeJSON(dir, name string, v any, exclusive bool) error {
	if !validName(name) {
		return fmt.Errorf("unsafe file name %q", name)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	d := filepath.Join(s.root, dir)
	tmp, err := os.CreateTemp(d, tempPrefix+"*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := writeSync(tmp, data); err != nil {
		return err
	}
	final := filepath.Join(d, name+".json")
	if exclusive {
		if err := os.Link(tmp.Name(), final); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return ErrExists
			}
			return err
		}
	} else if err := os.Rename(tmp.Name(), final); err != nil {
		return err
	}
	return syncDir(d)
}

// writeSync writes data, fsyncs and closes f.
func writeSync(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// removeFile deletes dir/name.json. A file that is already gone is not an error.
func (s *Store) removeFile(dir, name string) error {
	if !validName(name) {
		return fmt.Errorf("unsafe file name %q", name)
	}
	err := os.Remove(filepath.Join(s.root, dir, name+".json"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// CleanTemp removes the temp files a crashed write left behind. Call it once at start, while holding the instance
// lock. Never call it while the hub runs: a temp file may be another goroutine's write in progress, and removing it
// makes that write fail.
func (s *Store) CleanTemp() error {
	for _, d := range []string{dirRuns, dirEvents, dirOutbox} {
		ents, err := os.ReadDir(filepath.Join(s.root, d))
		if err != nil {
			return err
		}
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), tempPrefix) {
				if err := os.Remove(s.path(d, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
		}
	}
	return nil
}

// loadDir reads every file of dir with decode. Files that cannot be read, do not decode, or whose name does not match
// their id go to quarantine/ and their new paths are returned. Temp files are skipped: they belong to a write in
// progress (CleanTemp removes the leftovers of a crash). A file that vanishes between the directory listing and the
// read was deleted or replaced by someone else; it is skipped, not quarantined.
func loadDir[T any](s *Store, dir string, decode func([]byte) (T, error), idOf func(T) string) ([]T, []string, error) {
	ents, err := os.ReadDir(filepath.Join(s.root, dir))
	if err != nil {
		return nil, nil, err
	}
	var out []T
	var bad []string
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, tempPrefix) {
			continue
		}
		v, err := readOne(s, dir, name, decode, idOf)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			q, qerr := s.quarantine(dir, name)
			if qerr != nil {
				return nil, nil, qerr
			}
			bad = append(bad, q)
			continue
		}
		out = append(out, v)
	}
	return out, bad, nil
}

func readOne[T any](s *Store, dir, name string, decode func([]byte) (T, error), idOf func(T) string) (T, error) {
	var zero T
	if e, ok := strings.CutSuffix(name, ".json"); !ok || e == "" {
		return zero, errors.New("not a json file")
	}
	b, err := os.ReadFile(s.path(dir, name))
	if err != nil {
		return zero, err
	}
	v, err := decode(b)
	if err != nil {
		return zero, err
	}
	if idOf(v)+".json" != name {
		return zero, errors.New("file name and id differ")
	}
	return v, nil
}

// quarantine moves a bad file out of the way and returns where it went.
func (s *Store) quarantine(dir, name string) (string, error) {
	dst := s.path(dirQuarantine, fmt.Sprintf("%s-%s.%d", dir, name, time.Now().UnixNano()))
	if err := os.Rename(s.path(dir, name), dst); err != nil {
		return "", err
	}
	return dst, nil
}

func sortBy[T any](v []T, less func(a, b T) bool) {
	sort.SliceStable(v, func(i, j int) bool { return less(v[i], v[j]) })
}
