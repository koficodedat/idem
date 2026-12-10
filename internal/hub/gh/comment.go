package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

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
// An error is returned only when trying again may help (GitHub or the network failed). A refusal that will not change
// (no permission, the pull request is gone) is written to the log and dropped: it must not keep a run from being done.
func (p *Poster) comment(ctx context.Context, gh *github.Client, login string, e api.OutboxEntry) error {
	a, ok := status.Parse(status.Describe(e.Tree, e.Text))
	if !ok || a.OK || len(a.Failed) == 0 {
		return nil // nothing to name
	}
	body := commentBody(e, a)
	err := p.commentOn(ctx, gh, login, e, body)
	if err == nil || retryable(err) {
		return err
	}
	fmt.Fprintf(p.log, "idem hub: no pull request comment for %s (%v)\n", e.Sha, err)
	return nil
}

func (p *Poster) commentOn(ctx context.Context, gh *github.Client, login string, e api.OutboxEntry, body string) error {
	pulls, err := gh.PullsForCommit(ctx, e.Owner, e.Repo, e.Sha)
	if err != nil {
		return err
	}
	for _, pr := range pulls {
		if pr.State != "open" || pr.Head.Sha != e.Sha {
			continue // a closed pull request, or one whose head moved on: this failure is not about it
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
// else is an answer that will not change.
func retryable(err error) bool {
	var se *github.StatusError
	if !errors.As(err, &se) {
		return true
	}
	return se.Code >= 500 || se.Code == http.StatusTooManyRequests || se.Code == http.StatusRequestTimeout
}
