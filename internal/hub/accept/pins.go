// Package accept does what the hub does to a repository when it takes a run in (plan 3.2 and 9): it finds the facts
// about the commit itself, pins the commit with a ref so git cannot collect it while the run waits, and makes the
// empty runs directory the committed hook scripts look for.
package accept

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	idemgit "github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/hub/api"
)

// PinPrefix starts every pin ref. Nothing else is ever written or deleted under it.
const PinPrefix = "refs/idem/hub/"

// Pins creates and removes the pin refs of runs.
type Pins struct {
	mu       sync.Mutex
	released map[string]bool // run ids whose pin Sweep already removed
}

// New returns a Pins.
func New() *Pins { return &Pins{released: map[string]bool{}} }

// repoAt is the git handle for a common dir. Git commands run inside the common dir work for every worktree.
func repoAt(commonDir string) *idemgit.Repo {
	return &idemgit.Repo{Dir: commonDir, CommonDir: commonDir, GitDir: commonDir}
}

func checkPin(r api.Run) error {
	if !strings.HasPrefix(r.PinRef, PinPrefix) || len(r.PinRef) == len(PinPrefix) || strings.Contains(r.PinRef, "..") {
		return fmt.Errorf("run %s: %q is not a hub pin ref", r.ID, r.PinRef)
	}
	if r.Repo.CommonDir == "" {
		return fmt.Errorf("run %s has no repo", r.ID)
	}
	return nil
}

// Accept pins the run's commit at its PinRef and makes <common>/idem/runs/<sha>/. It is safe to repeat. A failure
// means the run cannot be kept safe, and the caller should not accept it.
func (p *Pins) Accept(r api.Run) error {
	if err := checkPin(r); err != nil {
		return err
	}
	if _, err := repoAt(r.Repo.CommonDir).Run("update-ref", r.PinRef, r.Sha); err != nil {
		return fmt.Errorf("pin %s: %w", r.PinRef, err)
	}
	if err := os.MkdirAll(filepath.Join(r.Repo.CommonDir, "idem", "runs", r.Sha), 0o755); err != nil {
		return fmt.Errorf("make runs directory: %w", err)
	}
	p.mu.Lock()
	delete(p.released, r.ID)
	p.mu.Unlock()
	return nil
}

// Release removes the run's pin. A pin that is already gone, or a repo that is gone, is not an error.
func (p *Pins) Release(r api.Run) error {
	if err := checkPin(r); err != nil {
		return err
	}
	if _, err := os.Stat(r.Repo.CommonDir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, err := repoAt(r.Repo.CommonDir).Run("update-ref", "-d", r.PinRef); err != nil {
		return fmt.Errorf("unpin %s: %w", r.PinRef, err)
	}
	return nil
}

// decided reports whether the run no longer needs its commit: the outcome is known.
func decided(r api.Run) bool { return r.State == api.StatePosting || r.State == api.StateDone }

// Sweep releases the pin of every run whose outcome is decided, once per run. The daemon calls it often; it only
// runs git for a run it has not released yet. It returns what failed.
func (p *Pins) Sweep(runs []api.Run) []error {
	var errs []error
	for _, r := range runs {
		if !decided(r) || r.PinRef == "" || p.isReleased(r.ID) {
			continue
		}
		if err := p.Release(r); err != nil {
			errs = append(errs, err)
			continue
		}
		p.mark(r.ID)
	}
	return errs
}

func (p *Pins) isReleased(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.released[id]
}

func (p *Pins) mark(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.released[id] = true
}

// Reconcile removes every pin in the repos the runs name that belongs to no run waiting or working. It runs once at
// start: a crash between the end of a run and its Sweep, or a deleted run file, leaves such pins.
func (p *Pins) Reconcile(runs []api.Run) error {
	keep := map[string]bool{}
	repos := map[string]bool{}
	for _, r := range runs {
		repos[r.Repo.CommonDir] = true
		if !decided(r) {
			keep[r.PinRef] = true
		}
	}
	var errs []error
	for common := range repos {
		errs = append(errs, p.reconcileRepo(common, keep))
	}
	return errors.Join(errs...)
}

func (p *Pins) reconcileRepo(common string, keep map[string]bool) error {
	if common == "" {
		return nil
	}
	if _, err := os.Stat(common); err != nil {
		return nil // the repo is gone; its pins went with it
	}
	g := repoAt(common)
	out, err := g.Run("for-each-ref", "--format=%(refname)", PinPrefix)
	if err != nil {
		return err
	}
	var errs []error
	for _, ref := range strings.Fields(out) {
		if keep[ref] {
			continue
		}
		if _, err := g.Run("update-ref", "-d", ref); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
