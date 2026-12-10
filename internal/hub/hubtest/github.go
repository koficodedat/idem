package hubtest

import (
	"context"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// GitHub is a fake commit-status API and a core.Poster. It answers 422 for a sha it does not know, takes scripted
// answers first, and otherwise says 201. A post whose entry id it has already accepted is counted as a repeat and
// not recorded again, like a receiver that treats a re-sent status as harmless.
type GitHub struct {
	mu      sync.Mutex
	Clock   *Clock          // when set, calls are stamped with its time
	Unknown map[string]bool // shas GitHub does not have yet (answer 422)
	Script  []int           // answers to give first, in order; 0 means a transport error
	Calls   []Call          // every call, in order
	Posts   []api.OutboxEntry
	Repeats int
	seen    map[string]bool
}

// Call is one attempt.
type Call struct {
	Entry  api.OutboxEntry
	At     time.Time
	Status int
}

// Post implements core.Poster.
func (g *GitHub) Post(_ context.Context, e api.OutboxEntry) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	status := g.answer(e)
	var at time.Time
	if g.Clock != nil {
		at = g.Clock.Now()
	}
	g.Calls = append(g.Calls, Call{Entry: e, At: at, Status: status})
	if status == 0 {
		return 0, errTransport
	}
	if status/100 == 2 {
		g.record(e)
	}
	return status, nil
}

type transportError struct{}

func (transportError) Error() string { return "connection refused" }

var errTransport error = transportError{}

func (g *GitHub) answer(e api.OutboxEntry) int {
	if len(g.Script) > 0 {
		s := g.Script[0]
		g.Script = g.Script[1:]
		return s
	}
	if g.Unknown[e.Sha] {
		return 422
	}
	return 201
}

func (g *GitHub) record(e api.OutboxEntry) {
	if g.seen == nil {
		g.seen = map[string]bool{}
	}
	if g.seen[e.ID] {
		g.Repeats++
		return
	}
	g.seen[e.ID] = true
	g.Posts = append(g.Posts, e)
}

// Land makes GitHub know the sha: later posts for it are accepted.
func (g *GitHub) Land(sha string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.Unknown, sha)
}

// Accepted returns the statuses GitHub took for a sha, in order, each entry once.
func (g *GitHub) Accepted(sha string) []api.OutboxEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []api.OutboxEntry
	for _, p := range g.Posts {
		if p.Sha == sha {
			out = append(out, p)
		}
	}
	return out
}

// CallCount is the number of attempts so far.
func (g *GitHub) CallCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.Calls)
}
