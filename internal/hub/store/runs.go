package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

var hexSha = regexp.MustCompile(`^[0-9a-fA-F]{7,}$`)

// NewRunID builds "r-YYYYMMDD-HHMMSS-<7 hex of the sha>" from the UTC time. Two runs of one sha in one second share
// an id; Create then fails with ErrExists and the caller picks the next second.
func NewRunID(at time.Time, sha string) (string, error) {
	if !hexSha.MatchString(sha) {
		return "", fmt.Errorf("not a commit sha: %q", sha)
	}
	return "r-" + at.UTC().Format("20060102-150405") + "-" + strings.ToLower(sha[:7]), nil
}

// Create writes a new run file and fails with ErrExists if the id is taken. When Create returns nil the run is on
// disk and survives a crash.
func (s *Store) Create(r api.Run) error { return s.writeJSON(dirRuns, r.ID, r, true) }

// Save writes a run file, replacing the old one.
func (s *Store) Save(r api.Run) error { return s.writeJSON(dirRuns, r.ID, r, false) }

// DeleteRun removes a run file. It is for tests and for clearing old runs, not part of a run's life.
func (s *Store) DeleteRun(id string) error { return s.removeFile(dirRuns, id) }

// DeleteEvents removes a run's event log. A log that is not there is not an error.
func (s *Store) DeleteEvents(runID string) error {
	if !validName(runID) {
		return fmt.Errorf("unsafe run id %q", runID)
	}
	err := os.Remove(s.path(dirEvents, runID+".jsonl"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// LoadRuns reads every run, oldest submission first. Unreadable files are quarantined and listed in the second
// result; they never stop the load.
func (s *Store) LoadRuns() ([]api.Run, []string, error) {
	runs, bad, err := loadDir(s, dirRuns, api.DecodeRun, func(r api.Run) string { return r.ID })
	sortBy(runs, func(a, b api.Run) bool {
		if !a.Submitted.Equal(b.Submitted) {
			return a.Submitted.Before(b.Submitted)
		}
		return a.ID < b.ID
	})
	return runs, bad, err
}

// AppendEvent adds one line to the run's event log and fsyncs it.
//
// Known limit (left as is, it is cosmetic): if a crash cut the previous line short, the next event is appended to
// the torn text and both lines are lost to Events. The log is progress for a person, not state the hub relies on.
func (s *Store) AppendEvent(ev api.Event) error {
	if !validName(ev.RunID) {
		return fmt.Errorf("unsafe run id %q", ev.RunID)
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.path(dirEvents, ev.RunID+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return writeSync(f, append(line, '\n'))
}

// Events reads the run's log. A line that does not parse (a write cut short by a crash) is skipped. A run with no
// log has no events.
func (s *Store) Events(runID string) ([]api.Event, error) {
	if !validName(runID) {
		return nil, fmt.Errorf("unsafe run id %q", runID)
	}
	f, err := os.Open(s.path(dirEvents, runID+".jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []api.Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		var ev api.Event
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out, sc.Err()
}
