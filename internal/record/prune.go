package record

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Prune removes run records and logs older than retention (design §6.1). Pass records are kept, and so is each
// sha's latest full container run, whatever its age: it is attestation evidence.
func (s Store) Prune(now time.Time, retention time.Duration) error {
	cutoff := now.Add(-retention)
	shas, _ := os.ReadDir(filepath.Join(s.Dir, "runs"))
	var errs []error
	for _, d := range shas {
		sha := d.Name()
		if !hexID.MatchString(sha) {
			continue
		}
		runs, err := s.Runs(sha)
		if err != nil {
			errs = append(errs, err) // never prune what can't be read: it may be the evidence
			continue
		}
		keep := ""
		latest, _ := s.LatestFull(sha)
		if latest != nil {
			keep = latest.ID
		}
		kept := map[string]bool{}
		for _, r := range runs {
			if r.ID == keep || !r.At.Before(cutoff) {
				kept[r.ID] = true
				continue
			}
			errs = append(errs, rmIgnoreMissing(filepath.Join(s.runsDir(sha), r.ID+".json")))
			if runID.MatchString(r.ID) {
				errs = append(errs, rmAllIgnoreMissing(s.LogsDir(sha, r.ID)))
			}
		}
		if len(kept) == 0 {
			_ = os.Remove(s.runsDir(sha))
		}
	}
	// Log directories with no run record left (e.g. written by a crashed run).
	logShas, _ := os.ReadDir(filepath.Join(s.Dir, "logs"))
	for _, d := range logShas {
		runs, _ := os.ReadDir(filepath.Join(s.Dir, "logs", d.Name()))
		for _, r := range runs {
			if _, err := os.Stat(filepath.Join(s.runsDir(d.Name()), r.Name()+".json")); !os.IsNotExist(err) {
				if err != nil {
					errs = append(errs, err)
				}
				continue // the run record exists, or can't be checked: keep its logs
			}
			if info, err := r.Info(); err == nil && info.ModTime().Before(cutoff) {
				errs = append(errs, rmAllIgnoreMissing(filepath.Join(s.Dir, "logs", d.Name(), r.Name())))
			}
		}
	}
	return errors.Join(errs...)
}

func rmIgnoreMissing(p string) error {
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func rmAllIgnoreMissing(p string) error { return os.RemoveAll(p) }
