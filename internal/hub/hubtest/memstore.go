package hubtest

import (
	"encoding/json"
	"errors"
	"sort"
	"sync"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/store"
)

// MemStore is an in-memory core.Store. It keeps JSON bytes, like the disk store, so a value that does not survive
// a round trip fails here too. Several engines can share one MemStore one after another: that is a restart.
type MemStore struct {
	mu     sync.Mutex
	runs   map[string][]byte
	events map[string][]api.Event
	outbox map[string][]byte
}

// NewMemStore returns an empty store.
func NewMemStore() *MemStore {
	return &MemStore{runs: map[string][]byte{}, events: map[string][]api.Event{}, outbox: map[string][]byte{}}
}

// CleanTemp does nothing: memory has no half-written files.
func (m *MemStore) CleanTemp() error { return nil }

func (m *MemStore) Create(r api.Run) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.runs[r.ID]; ok {
		return store.ErrExists
	}
	return m.put(m.runs, r.ID, r)
}

func (m *MemStore) Save(r api.Run) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.put(m.runs, r.ID, r)
}

func (m *MemStore) put(into map[string][]byte, id string, v any) error {
	if id == "" {
		return errors.New("no id")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	into[id] = b
	return nil
}

func (m *MemStore) LoadRuns() ([]api.Run, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Run
	for _, b := range m.runs {
		r, err := api.DecodeRun(b)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Submitted.Equal(out[j].Submitted) {
			return out[i].Submitted.Before(out[j].Submitted)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil, nil
}

func (m *MemStore) AppendEvent(ev api.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events[ev.RunID] = append(m.events[ev.RunID], ev)
	return nil
}

func (m *MemStore) Events(runID string) ([]api.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]api.Event(nil), m.events[runID]...), nil
}

func (m *MemStore) PutOutbox(e api.OutboxEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.put(m.outbox, e.ID, e)
}

func (m *MemStore) GetOutbox(id string) (api.OutboxEntry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.outbox[id]
	if !ok {
		return api.OutboxEntry{}, false, nil
	}
	e, err := api.DecodeOutboxEntry(b)
	return e, err == nil, err
}

func (m *MemStore) ListOutbox() ([]api.OutboxEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.OutboxEntry
	for _, b := range m.outbox {
		e, err := api.DecodeOutboxEntry(b)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// DeleteRun removes a run, like store.Store.DeleteRun.
func (m *MemStore) DeleteRun(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.runs, id)
	return nil
}

// DeleteEvents removes a run's event log, like store.Store.DeleteEvents.
func (m *MemStore) DeleteEvents(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.events, id)
	return nil
}

func (m *MemStore) DeleteOutbox(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.outbox, id)
	return nil
}
