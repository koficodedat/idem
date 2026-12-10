package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/koficodedat/idem/internal/hub/api"
)

// PutOutbox writes an outbox entry, replacing the old file of that id.
func (s *Store) PutOutbox(e api.OutboxEntry) error { return s.writeJSON(dirOutbox, e.ID, e, false) }

// GetOutbox reads one entry. ok is false when there is no such entry.
func (s *Store) GetOutbox(id string) (api.OutboxEntry, bool, error) {
	if !validName(id) {
		return api.OutboxEntry{}, false, fmt.Errorf("unsafe file name %q", id)
	}
	b, err := os.ReadFile(s.path(dirOutbox, id+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return api.OutboxEntry{}, false, nil
	}
	if err != nil {
		return api.OutboxEntry{}, false, err
	}
	e, err := api.DecodeOutboxEntry(b)
	return e, err == nil, err
}

// DeleteOutbox removes an entry. One that is already gone is not an error.
func (s *Store) DeleteOutbox(id string) error { return s.removeFile(dirOutbox, id) }

// ListOutbox reads every entry, oldest first. Unreadable files are quarantined.
func (s *Store) ListOutbox() ([]api.OutboxEntry, error) {
	es, _, err := loadDir(s, dirOutbox, api.DecodeOutboxEntry, func(e api.OutboxEntry) string { return e.ID })
	sortBy(es, func(a, b api.OutboxEntry) bool {
		if !a.Created.Equal(b.Created) {
			return a.Created.Before(b.Created)
		}
		return a.ID < b.ID
	})
	return es, err
}
