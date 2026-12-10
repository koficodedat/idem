package core_test

import (
	"context"
	"crypto/sha1"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
	"github.com/koficodedat/idem/internal/hub/store"
)

var epoch = time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

// hex40 makes a 40-character hex string from a short tag, so tests can name shas.
func hex40(tag string) string {
	return fmt.Sprintf("%x", sha1.Sum([]byte(tag)))
}

// sub builds a submission for repo alpha. Each tag names a sha; branch "main" is the default branch.
func sub(tag, branch, treeTag string) api.Run {
	return api.Run{
		Repo: api.RepoRef{
			CommonDir: "/w/alpha/.git", MainDir: "/w/alpha", Name: "alpha",
			GitHub: []api.GitHubRemote{{Remote: "origin", Owner: "acme", Name: "alpha"}},
		},
		Sha: hex40(tag), Tree: hex40("tree-" + treeTag), Ref: "refs/heads/" + branch,
		Remotes: []string{"origin"}, Class: api.ClassNormal, DefaultBranch: branch == "main",
		Source: api.Source{Kind: api.SourceLocalRepo, Path: "/w/alpha/.git", Sha: hex40(tag)},
	}
}

// rig is one hub on fake parts. restart replaces the engine and keeps the disk, GitHub and clock: a crash.
type rig struct {
	t      *testing.T
	store  core.Store
	clock  *hubtest.Clock
	worker *hubtest.Worker
	gh     *hubtest.GitHub
	sp     *hubtest.Spawner
	eng    *core.Engine
	set    policy.Settings
	hist   func() policy.History // the metrics log for the expected wait; nil: none
	ended  func(api.Run)         // OnEnded; nil: none
	custom core.Worker           // replaces the scripted worker when set
	// pageURL is the run page's link for a run; nil: no page.
	pageURL func(runID string) string
	// health is the source the engine pauses on; nil: the engine never pauses.
	health  core.HealthSource
	minFree uint64 // the free space under which the engine pauses; 0: the default
	onPause func(*api.Pause)

	mu   sync.Mutex
	errs []error
}

func newRig(t *testing.T, set policy.Settings) *rig {
	t.Helper()
	clk := hubtest.NewClock(epoch)
	r := &rig{t: t, store: hubtest.NewMemStore(), clock: clk, worker: hubtest.NewWorker(), gh: &hubtest.GitHub{Clock: clk}, set: set}
	r.restart()
	return r
}

func (r *rig) restart() {
	r.t.Helper()
	r.sp = &hubtest.Spawner{}
	r.eng = r.newEngine(r.store)
	if err := r.eng.Start(context.Background()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) newEngine(s core.Store) *core.Engine {
	var w core.Worker = r.worker
	if r.custom != nil {
		w = r.custom
	}
	return core.New(core.Options{
		Store: s, Worker: w, Poster: r.gh, Clock: r.clock, Settings: r.set, Spawn: r.sp.Spawn,
		History: r.hist, OnEnded: r.ended, PageURL: r.pageURL, Health: r.health, MinFree: r.minFree, OnPause: r.onPause,
		OnError: func(err error) { r.mu.Lock(); r.errs = append(r.errs, err); r.mu.Unlock() },
	})
}

func (r *rig) submit(s api.Run) api.Run {
	r.t.Helper()
	res, err := r.eng.Submit(s)
	if err != nil {
		r.t.Fatal(err)
	}
	r.clock.Advance(time.Second)
	return res.Run
}

func (r *rig) get(sha string) api.Run {
	r.t.Helper()
	var found []api.Run
	for _, run := range r.eng.Runs() {
		if run.Sha == hex40(sha) {
			found = append(found, run)
		}
	}
	if len(found) != 1 {
		r.t.Fatalf("want one run of %q, got %d", sha, len(found))
	}
	return found[0]
}

// settle runs every task and delivers every post until nothing is left to do.
func (r *rig) settle() {
	r.t.Helper()
	for i := 0; i < 200; i++ {
		r.sp.RunAll()
		if _, err := r.eng.Flush(context.Background()); err != nil {
			r.t.Fatal(err)
		}
		if r.sp.Pending() == 0 && r.undelivered() == 0 {
			return
		}
		r.clock.Advance(time.Minute)
	}
	r.t.Fatal("did not settle")
}

func (r *rig) undelivered() int {
	es, err := r.store.ListOutbox()
	if err != nil {
		r.t.Fatal(err)
	}
	n := 0
	for _, e := range es {
		if !e.Delivered {
			n++
		}
	}
	return n
}

func (r *rig) noErrors() {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, err := range r.errs {
		r.t.Errorf("engine reported: %v", err)
	}
}

// finals returns the final posts GitHub accepted for the sha.
func (r *rig) finals(sha string) []api.OutboxEntry {
	var out []api.OutboxEntry
	for _, e := range r.gh.Accepted(hex40(sha)) {
		if e.Final() {
			out = append(out, e)
		}
	}
	return out
}

// diskStore opens a real store in a scratch directory.
func diskStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir() + "/hub")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var _ core.Store = (*store.Store)(nil)
var _ core.Store = (*hubtest.MemStore)(nil)
var _ core.Worker = (*hubtest.Worker)(nil)
var _ core.Poster = (*hubtest.GitHub)(nil)
var _ core.Clock = (*hubtest.Clock)(nil)
var _ core.Clock = core.Real{}
