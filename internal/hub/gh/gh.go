// Package gh is the hub's real poster: it implements core.Poster over GitHub's commit-status API (hub plan 3.2, 17).
//
// The rules about what may be posted are not here. They live in internal/poster, which this package calls for every
// post: nothing changes is not posted twice, a pending or an error never goes over a trusted success for the same tree,
// and at most 900 statuses of a commit are non-final, so the final status always has room. This package supplies the
// rest: the token, the status description, the mapping of GitHub's answer to the outbox's retry rule, and the rerun of
// a verify run that failed on the pending status.
package gh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/poster"
	"github.com/koficodedat/idem/internal/record"
	"github.com/koficodedat/idem/internal/status"
)

// repairBudget bounds one rerun after a pass: the wait for the verify run (two minutes) and the rerun calls.
const repairBudget = 3 * time.Minute

// Options set up a Poster. The zero value posts to GitHub with GH_TOKEN, else `gh auth token`.
type Options struct {
	// BaseURL is the API endpoint; default IDEM_GITHUB_API when set (https, or http for this machine), else GitHub.
	BaseURL string
	// HTTP is the client for every call; default one with a 30 s timeout.
	HTTP *http.Client
	// Token reads the token for one post. It is called for every post and its answer is used for that post and its
	// rerun only. Default github.TokenContext.
	Token func(ctx context.Context) (string, error)
	// Trusted are logins whose idem status counts as ours, besides the one the token posts as (IDEM_TRUSTED).
	Trusted []string
	// RepoDir gives the repository a run belongs to, by the run's id. It must answer the repository's SHARED git common
	// dir (git rev-parse --path-format=absolute --git-common-dir), the one directory every checkout and linked
	// worktree of the repository shares, never a worktree's own git dir (<common>/worktrees/<name>): the posting lock
	// and the posted markers live in <common>/idem, where the git hook and `idem attest` look, and the rerun after a
	// pass reads the commit's workflow files from it. The directory must exist: a missing one is never created, and
	// the post goes out without the lock, with a line in Log. An empty answer means no lock, no marker and no rerun.
	//
	// Default: the Clone of the outbox entry, which is the common dir the run was submitted with (api.RepoRef.CommonDir).
	// The hub's real poster is built without RepoDir. Tests set it.
	RepoDir func(runID string) string
	// StateDir is idem's state directory, which the rerun's App names; default app.StateDir().
	StateDir string
	// Log receives what the rerun says ("reran failed ci.yml run 5"); default none.
	Log io.Writer
	// PRComment makes the poster comment on the open pull requests of a commit after it posts the commit's final failure
	// (hub.yml: pr-comment). Default off. See comment.go.
	PRComment bool
	// CommentBackoff is the wait before the second try of a comment, doubled before the third; default 1 s. See
	// comment.go.
	CommentBackoff time.Duration
}

// Poster implements core.Poster.
type Poster struct {
	o      Options
	ctx    context.Context
	cancel context.CancelFunc
	log    io.Writer
	wg     sync.WaitGroup

	mu       sync.Mutex
	repairs  map[string]bool // owner/repo@sha with a rerun under way
	closeOne sync.Once
}

var _ core.Poster = (*Poster)(nil)

// New returns a poster. Close it when the hub stops.
func New(o Options) *Poster {
	if o.Token == nil {
		o.Token = github.TokenContext
	}
	if o.StateDir == "" {
		o.StateDir = app.StateDir()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Poster{o: o, ctx: ctx, cancel: cancel, log: &lockedWriter{w: logOrDiscard(o.Log)}, repairs: map[string]bool{}}
}

func logOrDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// Close stops the reruns that are waiting and waits for them to end.
func (p *Poster) Close() {
	p.closeOne.Do(p.cancel)
	p.wg.Wait()
}

// Wait waits for the reruns under way to end.
func (p *Poster) Wait() { p.wg.Wait() }

// Post delivers one status. It returns a 2xx status when GitHub has the status, or a reason to leave it out (it is
// the same as the newest one, or it would hide a pass, or only final statuses are left room). Anything else is for the
// outbox to try again: the HTTP status of GitHub's answer (422 when the commit has not arrived yet, 5xx), or 0 and an
// error when no answer came back, the token could not be read included.
func (p *Poster) Post(ctx context.Context, e api.OutboxEntry) (int, error) {
	base, err := p.base()
	if err != nil {
		return 0, err
	}
	tok, err := p.o.Token(ctx)
	if err != nil {
		return 0, err
	}
	// One attempt: the outbox owns the backoff, and a loop here would hold its flush.
	gh := &github.Client{Token: tok, BaseURL: base, HTTP: p.o.HTTP, Retries: 1}
	login, err := gh.Login(ctx)
	if err != nil {
		return answer(err)
	}
	pr := poster.Poster{API: gh, Login: login, Trusted: p.o.Trusted}
	var res poster.Result
	err = p.underPostLock(e, func(st *record.Store) error {
		var perr error
		res, perr = pr.PostIfChanged(ctx, poster.Post{Owner: e.Owner, Repo: e.Repo, Sha: e.Sha, State: string(e.State),
			Description: status.Describe(e.Tree, e.Text), TargetURL: e.TargetURL})
		if perr == nil && st != nil {
			p.remember(st, e)
		}
		return perr
	})
	if err != nil {
		return answer(err)
	}
	p.repairAfter(e, gh)
	if p.wantsComment(e) {
		p.comment(ctx, gh, login, e) // best effort: it never keeps the status from counting as delivered
	}
	if res.Posted {
		return http.StatusCreated, nil
	}
	return http.StatusOK, nil
}

// repoDir is the git common dir of the repository an entry's run belongs to: RepoDir's answer when it is set, else the
// entry's own Clone. "" means unknown.
func (p *Poster) repoDir(e api.OutboxEntry) string {
	if p.o.RepoDir != nil {
		return p.o.RepoDir(e.RunID)
	}
	return e.Clone
}

// underPostLock runs post under the commit's posting lock, the one the git hook and `idem attest` take, so a hub's
// delivery and a hook's cannot cross, and passes post the store the markers live in. A run whose repository the poster
// cannot find, or a lock that cannot be taken (a disk problem: retrying would not help), posts without it.
func (p *Poster) underPostLock(e api.OutboxEntry, post func(*record.Store) error) error {
	dir := p.repoDir(e)
	if dir == "" {
		return post(nil)
	}
	// A directory that is not there is not made: it is a repository that was moved or deleted, and a lock directory
	// created in its place would be litter in the wrong place. The post goes out without the lock.
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		fmt.Fprintf(p.log, "idem hub: no post lock for %s (repository %s is not a directory); posting without it\n", e.Sha, dir)
		return post(nil)
	}
	st := record.Store{Dir: filepath.Join(dir, "idem")}
	var err error
	locked := false
	lerr := st.WithPostLock(e.Sha, func() error {
		locked = true
		err = post(&st)
		return nil
	})
	if !locked {
		fmt.Fprintf(p.log, "idem hub: no post lock for %s (%v); posting without it\n", e.Sha, lerr)
		return post(nil)
	}
	return err
}

// remember keeps the store's marker true to what the hub delivered: a final success is marked posted, so the pre-push
// hook does not post the same status again, and a final failure clears the mark, so a later success is posted again
// (design §7.1).
func (p *Poster) remember(st *record.Store, e api.OutboxEntry) {
	if !e.Final() {
		return
	}
	switch e.State {
	case api.PostSuccess:
		if err := st.MarkPosted(e.Owner, e.Repo, e.Sha, time.Now()); err != nil {
			fmt.Fprintf(p.log, "idem hub: could not mark %s posted (%v)\n", e.Sha, err)
		}
	case api.PostFailure:
		st.ClearPosted(e.Sha)
	}
}

func (p *Poster) base() (string, error) {
	if p.o.BaseURL != "" {
		return p.o.BaseURL, nil
	}
	return github.APIBaseFromEnv()
}

// answer maps a failed call to what the outbox records: GitHub's own status when it answered, else 0.
func answer(err error) (int, error) {
	var se *github.StatusError
	if errors.As(err, &se) {
		return se.Code, err
	}
	return 0, err
}

// repairAfter starts the rerun of a failed verify run after a pass. The verify action fails at once on a pending
// status, so the check of the commit is red until the pass arrives, and a rerun is what turns it green (plan 17.1).
// The wait for the verify run to finish takes up to two minutes, so it never runs in the caller's goroutine.
func (p *Poster) repairAfter(e api.OutboxEntry, gh *github.Client) {
	if !e.Final() || e.State != api.PostSuccess {
		return
	}
	dir := p.repoDir(e)
	if dir == "" || !p.claim(e) {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer p.release(e)
		ctx, cancel := context.WithTimeout(p.ctx, repairBudget)
		defer cancel()
		a := app.ForRepo(&git.Repo{Dir: dir, CommonDir: dir, GitDir: dir}, p.log, nil, p.o.StateDir)
		a.GitHub = gh
		a.RepairCI(ctx, e.Owner, e.Repo, e.Sha)
	}()
}

func key(e api.OutboxEntry) string { return e.Owner + "/" + e.Repo + "@" + e.Sha }

// claim says the commit has no rerun under way yet, and marks it: a repeated final entry must not start a second.
func (p *Poster) claim(e api.OutboxEntry) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.repairs[key(e)] {
		return false
	}
	p.repairs[key(e)] = true
	return true
}

func (p *Poster) release(e api.OutboxEntry) {
	p.mu.Lock()
	delete(p.repairs, key(e))
	p.mu.Unlock()
}

// lockedWriter lets several reruns share one log.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}
