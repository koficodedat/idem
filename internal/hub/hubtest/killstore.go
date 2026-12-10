package hubtest

import (
	"errors"
	"sync"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
)

// ErrKilled is what every call returns once the process is "dead".
var ErrKilled = errors.New("killed")

// KillStore wraps a core.Store and kills the engine at its Nth write. A kill is a process death: the write either
// did not happen (Before) or happened and the engine never heard (After). Every call after that fails, so nothing
// else reaches the inner store. Reads count nothing and work until the kill.
type KillStore struct {
	core.Store
	mu     sync.Mutex
	killAt int  // 1-based index of the write that kills; 0 never kills
	after  bool // the write lands, then the process dies
	writes int
	dead   bool
}

// NewKillStore wraps inner. killAt is the 1-based number of the write to die at (0: never).
func NewKillStore(inner core.Store, killAt int, after bool) *KillStore {
	return &KillStore{Store: inner, killAt: killAt, after: after}
}

// Writes is how many writes were attempted.
func (k *KillStore) Writes() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.writes
}

// Dead reports whether the kill happened.
func (k *KillStore) Dead() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.dead
}

// write runs do as the next write, or kills.
func (k *KillStore) write(do func() error) error {
	k.mu.Lock()
	if k.dead {
		k.mu.Unlock()
		return ErrKilled
	}
	k.writes++
	hit := k.killAt != 0 && k.writes == k.killAt
	if hit && !k.after {
		k.dead = true
		k.mu.Unlock()
		return ErrKilled
	}
	k.mu.Unlock()
	err := do()
	if hit {
		k.mu.Lock()
		k.dead = true
		k.mu.Unlock()
		return ErrKilled
	}
	return err
}

func (k *KillStore) read() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.dead {
		return ErrKilled
	}
	return nil
}

func (k *KillStore) Create(r api.Run) error {
	return k.write(func() error { return k.Store.Create(r) })
}
func (k *KillStore) Save(r api.Run) error { return k.write(func() error { return k.Store.Save(r) }) }
func (k *KillStore) AppendEvent(ev api.Event) error {
	return k.write(func() error { return k.Store.AppendEvent(ev) })
}
func (k *KillStore) PutOutbox(e api.OutboxEntry) error {
	return k.write(func() error { return k.Store.PutOutbox(e) })
}
func (k *KillStore) DeleteOutbox(id string) error {
	return k.write(func() error { return k.Store.DeleteOutbox(id) })
}

func (k *KillStore) LoadRuns() ([]api.Run, []string, error) {
	if err := k.read(); err != nil {
		return nil, nil, err
	}
	return k.Store.LoadRuns()
}

func (k *KillStore) GetOutbox(id string) (api.OutboxEntry, bool, error) {
	if err := k.read(); err != nil {
		return api.OutboxEntry{}, false, err
	}
	return k.Store.GetOutbox(id)
}

func (k *KillStore) ListOutbox() ([]api.OutboxEntry, error) {
	if err := k.read(); err != nil {
		return nil, err
	}
	return k.Store.ListOutbox()
}
