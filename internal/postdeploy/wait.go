package postdeploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/github"
)

// API is the GitHub reads and writes post-deploy steps use. *github.Client satisfies it.
type API interface {
	RunsForCommit(ctx context.Context, owner, repo, sha string) ([]github.Run, error)
	IssueComments(ctx context.Context, owner, repo string, number int) ([]string, error)
	Pull(ctx context.Context, owner, repo string, number int) (github.Pull, error)
	PullsForCommit(ctx context.Context, owner, repo, sha string) ([]github.Pull, error)
	Statuses(ctx context.Context, owner, repo, sha string) ([]github.Status, error)
	PostStatus(ctx context.Context, owner, repo, sha, state, description, statusContext string) error
}

// Subject is the commit (and pull request) a post-deploy run is about.
type Subject struct {
	Owner, Repo, Sha string
	PR               int
	On               string // the event that triggered the run, such as "push"
}

// Poll sets how a wait loops. Sleep and Now are injectable so tests never really sleep.
type Poll struct {
	Every time.Duration
	Now   func() time.Time
	Sleep func(context.Context, time.Duration) error
}

const (
	defaultEvery   = 10 * time.Second
	maxTransient   = 3 // consecutive API errors tolerated before one is returned
	unknownOutcome = "an unrecognized result"
)

// fatal marks a check error that is an answer, not a transient failure, so it is never retried.
type fatal struct{ error }

func (p Poll) every() time.Duration {
	if p.Every <= 0 {
		return defaultEvery
	}
	return p.Every
}

func (p Poll) sleep(ctx context.Context) error {
	if p.Sleep != nil {
		return p.Sleep(ctx, p.every())
	}
	t := time.NewTimer(p.every())
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// until calls check until it reports done or fails. An error from check is retried up to maxTransient times in a
// row. A failure after ctx ends returns the context's cause.
func until(ctx context.Context, p Poll, check func(context.Context) (bool, error)) error {
	failures := 0
	for {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		done, err := check(ctx)
		switch {
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case err != nil:
			var f fatal
			if errors.As(err, &f) {
				return f.error
			}
			if failures++; failures > maxTransient {
				return err
			}
		case done:
			return nil
		default:
			failures = 0
		}
		if err := p.sleep(ctx); err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return err
		}
	}
}

// WaitWorkflow polls until the newest run (highest ID) of the workflow file for this event completes. Success
// returns nil. Any other conclusion is an error. No such run yet keeps polling.
func WaitWorkflow(ctx context.Context, api API, p Poll, s Subject, file string) error {
	return until(ctx, p, func(ctx context.Context) (bool, error) {
		runs, err := api.RunsForCommit(ctx, s.Owner, s.Repo, s.Sha)
		if err != nil {
			return false, err
		}
		var newest *github.Run
		for i, r := range runs {
			if r.Event != s.On || !workflowFile(r.Path, file) {
				continue
			}
			if newest == nil || r.ID > newest.ID {
				newest = &runs[i]
			}
		}
		if newest == nil || newest.Status != "completed" {
			return false, nil
		}
		if newest.Conclusion == "success" {
			return true, nil
		}
		return false, fatal{fmt.Errorf("workflow %s ended with %s", file, conclusionName(newest.Conclusion))}
	})
}

// workflowFile reports whether a run's path is the workflow file, exactly. GitHub may add the ref the run used, as
// in ".github/workflows/build.yml@main" or "...@refs/pull/7/merge"; that part is cut off first.
func workflowFile(path, file string) bool {
	before, _, _ := strings.Cut(path, "@")
	return before == ".github/workflows/"+file
}

// conclusionName passes only GitHub's known conclusions into a message.
func conclusionName(c string) string {
	switch c {
	case "failure", "cancelled", "skipped", "timed_out", "action_required", "neutral", "stale", "startup_failure":
		return c
	}
	return unknownOutcome
}

// WaitComment polls until a comment on the pull request contains text.
func WaitComment(ctx context.Context, api API, p Poll, s Subject, text string) error {
	return until(ctx, p, func(ctx context.Context) (bool, error) {
		comments, err := api.IssueComments(ctx, s.Owner, s.Repo, s.PR)
		if err != nil {
			return false, err
		}
		for _, c := range comments {
			if strings.Contains(c, text) {
				return true, nil
			}
		}
		return false, nil
	})
}

// WaitURL polls until a GET of url answers 2xx. Other statuses and request errors keep polling until ctx ends.
func WaitURL(ctx context.Context, h Hosted, p Poll, url string) error {
	return until(ctx, p, func(ctx context.Context) (bool, error) {
		status, _, err := h.Get(ctx, url)
		return err == nil && status >= 200 && status < 300, nil
	})
}
