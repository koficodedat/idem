// Package selfupdate notices that the hub's own executable was replaced, for example by `brew upgrade`, so the hub can
// finish its work and exit and launchd can start the new binary (plan 7.2).
package selfupdate

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/koficodedat/idem/internal/hub/core"
)

// DefaultEvery is how often the hub looks at its executable.
const DefaultEvery = 30 * time.Second

// Stamp identifies one version of the executable: where its path resolves to now, and the file's time and size.
// /opt/homebrew/bin/idem resolves to a new Cellar directory after an upgrade, so the resolved path changes.
type Stamp struct {
	Path    string
	ModTime time.Time
	Size    int64
}

func changed(a, b Stamp) bool {
	return a.Path != b.Path || !a.ModTime.Equal(b.ModTime) || a.Size != b.Size
}

// ExecStat returns a function that stamps the file at path, following symlinks each time.
func ExecStat(path string) func() (Stamp, error) {
	return func() (Stamp, error) {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return Stamp{}, err
		}
		st, err := os.Stat(real)
		if err != nil {
			return Stamp{}, err
		}
		return Stamp{Path: real, ModTime: st.ModTime(), Size: st.Size()}, nil
	}
}

// Watcher compares the executable's stamp with the one it started with.
type Watcher struct {
	Stat     func() (Stamp, error)
	Every    time.Duration // default 30 s
	Clock    core.Clock
	OnChange func()      // called once, then Run returns
	OnError  func(error) // a failed stat; watching goes on (the files may be mid-replacement)

	gone bool // the last failed stat said the file does not exist
}

// Run takes the baseline, then checks every Every. It returns when the stamp changes (after OnChange) or ctx ends. If
// the baseline cannot be read it keeps trying: the first stamp that works becomes the baseline.
func (w *Watcher) Run(ctx context.Context) {
	every := w.Every
	if every <= 0 {
		every = DefaultEvery
	}
	base, haveBase := w.stamp(false)
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.Clock.After(every):
		}
		cur, ok := w.stamp(haveBase)
		if !ok {
			// After `brew upgrade` the link still names the old version's directory, which brew removed: the file is
			// gone, and that is the change this watcher exists to see.
			if haveBase && w.gone {
				w.OnChange()
				return
			}
			continue
		}
		if !haveBase {
			base, haveBase = cur, true
			continue
		}
		if changed(base, cur) {
			w.OnChange()
			return
		}
	}
}

// stamp reads the stamp. A file that is missing after the baseline was taken is the change itself, not an error to
// report (haveBase); every other failed stat is reported.
func (w *Watcher) stamp(haveBase bool) (Stamp, bool) {
	s, err := w.Stat()
	w.gone = errors.Is(err, fs.ErrNotExist)
	if err != nil {
		if w.OnError != nil && !(haveBase && w.gone) {
			w.OnError(err)
		}
		return Stamp{}, false
	}
	return s, true
}
