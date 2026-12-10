// Package accept does what the hub does to a repository when it takes a run in (plan 3.2 and 9): it finds the facts
// about the commit itself, pins the commit with a ref so git cannot collect it while the run waits, and makes the
// empty runs directory the committed hook scripts look for.
package accept

import (
	"bytes"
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

// sweepBatch bounds how many pins one Sweep releases, so a sweep is short whatever the history. A variable so a test
// can make it small.
var sweepBatch = 200

// Pins creates and removes the pin refs of runs. One lock covers a pin's git call and the released bookkeeping that
// goes with it, so Accept and Sweep never interleave on the same run.
type Pins struct {
	mu       sync.Mutex
	released map[string]bool // run ids whose pin is known to be gone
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
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accept(r)
}

func (p *Pins) accept(r api.Run) error {
	if err := checkPin(r); err != nil {
		return err
	}
	if _, err := repoAt(r.Repo.CommonDir).Run("update-ref", r.PinRef, r.Sha); err != nil {
		return fmt.Errorf("pin %s: %w", r.PinRef, err)
	}
	if err := os.MkdirAll(filepath.Join(r.Repo.CommonDir, "idem", "runs", r.Sha), 0o755); err != nil {
		return fmt.Errorf("make runs directory: %w", err)
	}
	delete(p.released, r.ID)
	return nil
}

// gone reports whether the repo directory does not exist. Any other failure to look is an error.
func gone(common string) (bool, error) {
	_, err := os.Stat(common)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect repo %s: %w", common, err)
	}
	return false, nil
}

// deleteRefs removes the refs in one git call. A ref that is already gone is not an error.
func deleteRefs(common string, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	var in bytes.Buffer
	for _, ref := range refs {
		in.WriteString("delete " + ref + "\n")
	}
	cmd := repoAt(common).Command("update-ref", "--stdin")
	cmd.Stdin = &in
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("unpin %d refs in %s: %w: %s", len(refs), common, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Release removes the run's pin. A pin that is already gone, or a repo that is gone, is not an error.
func (p *Pins) Release(r api.Run) error {
	if err := checkPin(r); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return releaseOne(r)
}

func releaseOne(r api.Run) error {
	if missing, err := gone(r.Repo.CommonDir); err != nil || missing {
		return err
	}
	return deleteRefs(r.Repo.CommonDir, []string{r.PinRef})
}

// decided reports whether the run no longer needs its commit: the outcome is known.
func decided(r api.Run) bool { return r.State == api.StatePosting || r.State == api.StateDone }

func tickOf(tick func()) func() {
	if tick == nil {
		return func() {}
	}
	return tick
}

// Sweep releases the pins of runs whose outcome is decided and that it has not released yet: at most sweepBatch per
// call, one git call per repo, with tick called before each call so a long sweep still shows progress. Runs that
// Reconcile released at start are skipped without any git call. It returns what failed.
func (p *Pins) Sweep(runs []api.Run, tick func()) []error {
	tick = tickOf(tick)
	p.mu.Lock()
	defer p.mu.Unlock()
	byRepo := map[string][]api.Run{}
	var order []string
	n := 0
	for _, r := range runs {
		if !decided(r) || r.PinRef == "" || p.released[r.ID] || n >= sweepBatch {
			continue
		}
		if err := checkPin(r); err != nil {
			continue
		}
		if _, seen := byRepo[r.Repo.CommonDir]; !seen {
			order = append(order, r.Repo.CommonDir)
		}
		byRepo[r.Repo.CommonDir] = append(byRepo[r.Repo.CommonDir], r)
		n++
	}
	var errs []error
	for _, common := range order {
		tick()
		if err := p.releaseRepo(common, byRepo[common]); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// releaseRepo deletes the pins of rs in one repo and marks them released. The caller holds the lock.
func (p *Pins) releaseRepo(common string, rs []api.Run) error {
	missing, err := gone(common)
	if err == nil && !missing {
		refs := make([]string, len(rs))
		for i, r := range rs {
			refs[i] = r.PinRef
		}
		err = deleteRefs(common, refs)
	}
	if err != nil {
		return err
	}
	for _, r := range rs {
		p.released[r.ID] = true
	}
	return nil
}

// Reconcile runs once at start and makes the pins match the runs on disk:
//   - a pin that belongs to no waiting or working run is removed, and every finished run counts as released, so
//     Sweep does not run git again for a history of old runs;
//   - a run that is still waiting or working is pinned again and gets its runs directory. A hub that died between
//     saving a run and pinning it leaves one of those.
//
// It calls tick between repos and runs. It returns what failed, joined.
func (p *Pins) Reconcile(runs []api.Run, tick func()) error {
	tick = tickOf(tick)
	p.mu.Lock()
	defer p.mu.Unlock()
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
		tick()
		errs = append(errs, p.reconcileRepo(common, keep))
	}
	for _, r := range runs {
		if decided(r) {
			p.released[r.ID] = true
			continue
		}
		tick()
		if err := p.accept(r); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *Pins) reconcileRepo(common string, keep map[string]bool) error {
	if common == "" {
		return nil
	}
	if missing, err := gone(common); err != nil || missing {
		return err // a repo that is gone took its pins with it; any other failure is reported
	}
	out, err := repoAt(common).Run("for-each-ref", "--format=%(refname)", PinPrefix)
	if err != nil {
		return err
	}
	var stale []string
	for _, ref := range strings.Fields(out) {
		if !keep[ref] {
			stale = append(stale, ref)
		}
	}
	return deleteRefs(common, stale)
}
