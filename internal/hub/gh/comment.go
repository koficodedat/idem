package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/status"
)

// commentMarker is the first line of the hub's comment. It is how the hub finds its own comment again to change it, so
// a pull request never has two.
const commentMarker = "<!-- idem hub: failed jobs -->"

// wantsComment says whether this entry may make a pull request comment: the option is on and the entry is a run's final
// failure. A pass, an error and a progress post never comment.
func (p *Poster) wantsComment(e api.OutboxEntry) bool {
	return p.o.PRComment && e.Final() && e.State == api.PostFailure
}

// comment makes or updates the one comment of each open pull request whose head is the failed commit. It names only the
// failed jobs, the commit and, when the run page is on, the run's link: no log, no tree, no passing job. It uses the
// client of the post (its token and login), which was read for this delivery only.
//
// The comment is best effort. It runs after the status is posted and never makes the entry undelivered: the outbox
// would retry the whole entry, and a comment that keeps failing would keep the run's final status in the outbox for
// good. A failure that may pass (the network, a 5xx, a rate limit) is tried commentAttempts times in all, waiting
// CommentBackoff and then twice that between tries; anything else (no permission, the pull request is gone, an answer
// that does not decode) is tried once. Then the reason goes to the log and the comment is left out. A comment that was
// made before a later pull request failed is found again by its marker, so a retry does not repeat it.
func (p *Poster) comment(ctx context.Context, gh *github.Client, login string, e api.OutboxEntry) {
	a, ok := status.Parse(status.Describe(e.Tree, e.Text))
	if !ok || a.OK || len(a.Failed) == 0 {
		return // nothing to name
	}
	body := commentBody(e, a)
	wait := p.o.CommentBackoff
	if wait <= 0 {
		wait = time.Second
	}
	var err error
	for attempt := 1; attempt <= commentAttempts; attempt++ {
		if err = p.commentOn(ctx, gh, login, e, body); err == nil {
			return
		}
		if !retryable(err) || attempt == commentAttempts {
			break
		}
		stopped := false
		select {
		case <-ctx.Done():
			stopped = true // the caller is going away
		case <-p.ctx.Done():
			stopped = true
		case <-time.After(wait):
			wait *= 2
		}
		if stopped {
			break
		}
	}
	fmt.Fprintf(p.log, "idem hub: no pull request comment for %s (%v)\n", e.Sha, err)
}

// commentAttempts is how many times one comment is tried when the failure may pass.
const commentAttempts = 3

func (p *Poster) commentOn(ctx context.Context, gh *github.Client, login string, e api.OutboxEntry, body string) error {
	pulls, err := gh.PullsForCommit(ctx, e.Owner, e.Repo, e.Sha)
	if err != nil {
		return err
	}
	for _, pr := range pulls {
		if pr.State != "open" || pr.Head.Sha != e.Sha {
			continue // a closed pull request, or one whose head moved on: this failure is not about it
		}
		// commits/<sha>/pulls can list a pull request of another repository (a fork's, into upstream). Its number is
		// that repository's, and a comment made under it here would land on an unrelated pull request.
		if !strings.EqualFold(pr.Base.Repo.FullName, e.Owner+"/"+e.Repo) {
			continue
		}
		if err := upsert(ctx, gh, login, e, pr.Number, body); err != nil {
			return err
		}
	}
	return nil
}

// upsert changes the pull request's comment of ours, or makes one. A comment is ours when it has the marker and was
// written by the login of the token.
func upsert(ctx context.Context, gh *github.Client, login string, e api.OutboxEntry, number int, body string) error {
	comments, err := gh.IssueComments(ctx, e.Owner, e.Repo, number)
	if err != nil {
		return err
	}
	for _, c := range comments {
		if c.ID == 0 || !strings.HasPrefix(c.Body, commentMarker) || !strings.EqualFold(c.Login, login) {
			continue
		}
		if c.Body == body {
			return nil
		}
		return gh.UpdateIssueComment(ctx, e.Owner, e.Repo, c.ID, body)
	}
	_, err = gh.CreateIssueComment(ctx, e.Owner, e.Repo, number, body)
	return err
}

// commentBody is the text of the comment. Job names are checked by status.Parse to be plain names.
func commentBody(e api.OutboxEntry, a status.Attestation) string {
	names := make([]string, len(a.Failed))
	for i, n := range a.Failed {
		names[i] = "`" + n + "`"
	}
	var b strings.Builder
	b.WriteString(commentMarker + "\n")
	fmt.Fprintf(&b, "idem: `%s` failed: %s", e.Sha[:min(7, len(e.Sha))], strings.Join(names, ", "))
	if a.Cut {
		b.WriteString(" and more")
	}
	b.WriteString("\n")
	if e.TargetURL != "" {
		fmt.Fprintf(&b, "\nRun: %s (opens on the machine that ran it)\n", e.TargetURL)
	}
	return b.String()
}

// retryable says whether a failed call may work later: no answer came, GitHub failed, or it asked to slow down. Anything
// else is an answer that will not change, an answer that does not decode included.
func retryable(err error) bool {
	var se *github.StatusError
	if errors.As(err, &se) {
		return se.Code >= 500 || se.Code == http.StatusTooManyRequests || se.Code == http.StatusRequestTimeout
	}
	var syntax *json.SyntaxError
	var kind *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &kind) || errors.Is(err, context.Canceled) {
		return false
	}
	return true
}
