package postdeploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/github"
)

type fakeAPI struct {
	runs     func(n int) ([]github.Run, error)
	comments func(n int) ([]github.Comment, error)
	calls    int
}

func (f *fakeAPI) RunsForCommit(context.Context, string, string, string) ([]github.Run, error) {
	f.calls++
	return f.runs(f.calls)
}
func (f *fakeAPI) IssueComments(context.Context, string, string, int) ([]github.Comment, error) {
	f.calls++
	return f.comments(f.calls)
}
func (f *fakeAPI) Pull(context.Context, string, string, int) (github.Pull, error) {
	return github.Pull{}, nil
}
func (f *fakeAPI) PullsForCommit(context.Context, string, string, string) ([]github.Pull, error) {
	return nil, nil
}
func (f *fakeAPI) Statuses(context.Context, string, string, string) ([]github.Status, error) {
	return nil, nil
}
func (f *fakeAPI) PostStatus(context.Context, string, string, string, string, string, string) error {
	return nil
}

func fakePoll() (Poll, *int) {
	sleeps := 0
	now := time.Unix(0, 0)
	return Poll{
		Every: time.Second,
		Now:   func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			sleeps++
			now = now.Add(d)
			return ctx.Err()
		},
	}, &sleeps
}

var subj = Subject{Owner: "o", Repo: "r", Sha: strings.Repeat("a", 40), PR: 3, On: "push"}

func run(id int64, path, event, status, concl string) github.Run {
	return github.Run{ID: id, Path: path, Event: event, Status: status, Conclusion: concl}
}

const wf = ".github/workflows/deploy.yml"

func TestWaitWorkflowPollsUntilSuccess(t *testing.T) {
	api := &fakeAPI{runs: func(n int) ([]github.Run, error) {
		switch n {
		case 1:
			return nil, nil
		case 2:
			return []github.Run{run(1, wf, "push", "in_progress", "")}, nil
		}
		return []github.Run{run(1, wf, "push", "completed", "success")}, nil
	}}
	p, sleeps := fakePoll()
	if err := WaitWorkflow(context.Background(), api, p, subj, "deploy.yml"); err != nil {
		t.Fatal(err)
	}
	if api.calls != 3 || *sleeps != 2 {
		t.Errorf("calls %d sleeps %d", api.calls, *sleeps)
	}
}

func TestWaitWorkflowNewestRunWins(t *testing.T) {
	api := &fakeAPI{runs: func(int) ([]github.Run, error) {
		return []github.Run{
			run(5, wf, "push", "completed", "success"),
			run(2, wf, "push", "completed", "failure"),
		}, nil
	}}
	p, _ := fakePoll()
	if err := WaitWorkflow(context.Background(), api, p, subj, "deploy.yml"); err != nil {
		t.Fatal(err)
	}
}

func TestWaitWorkflowNewestFailedIsAnError(t *testing.T) {
	api := &fakeAPI{runs: func(int) ([]github.Run, error) {
		return []github.Run{
			run(2, wf, "push", "completed", "success"),
			run(5, wf, "push", "completed", "failure"),
		}, nil
	}}
	p, _ := fakePoll()
	err := WaitWorkflow(context.Background(), api, p, subj, "deploy.yml")
	if err == nil || !strings.Contains(err.Error(), "failure") {
		t.Fatalf("err %v", err)
	}
}

func TestWaitWorkflowIgnoresOtherEventAndFile(t *testing.T) {
	api := &fakeAPI{runs: func(n int) ([]github.Run, error) {
		rs := []github.Run{
			run(9, wf, "pull_request", "completed", "failure"),
			run(8, ".github/workflows/predeploy.yml", "push", "completed", "failure"),
		}
		if n >= 2 {
			rs = append(rs, run(1, wf, "push", "completed", "success"))
		}
		return rs, nil
	}}
	p, sleeps := fakePoll()
	if err := WaitWorkflow(context.Background(), api, p, subj, "deploy.yml"); err != nil {
		t.Fatal(err)
	}
	if *sleeps != 1 {
		t.Errorf("sleeps %d", *sleeps)
	}
}

// GitHub's API reference shows a run's path with the ref it ran on: ".github/workflows/build.yml@main".
func TestWaitWorkflowMatchesARefQualifiedPath(t *testing.T) {
	api := &fakeAPI{runs: func(n int) ([]github.Run, error) {
		rs := []github.Run{run(9, ".github/workflows/predeploy.yml@main", "push", "completed", "failure")}
		if n >= 2 {
			rs = append(rs, run(1, wf+"@refs/heads/main", "push", "completed", "success"))
		}
		return rs, nil
	}}
	p, sleeps := fakePoll()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sleep := p.Sleep
	p.Sleep = func(ctx context.Context, d time.Duration) error {
		if *sleeps >= 5 {
			cancel()
		}
		return sleep(ctx, d)
	}
	if err := WaitWorkflow(ctx, api, p, subj, "deploy.yml"); err != nil {
		t.Fatal(err)
	}
	if *sleeps != 1 {
		t.Errorf("sleeps %d", *sleeps)
	}
}

// The run's path, without any ref, must be the workflow file in .github/workflows, exactly.
func TestWorkflowFile(t *testing.T) {
	for _, c := range []struct {
		path string
		want bool
	}{
		{".github/workflows/ci.yml", true},
		{".github/workflows/ci.yml@refs/pull/7/merge", true},
		{".github/workflows/ci.yml@main", true},
		{".github/workflows/other-ci.yml", false},
		{".github/workflows/sub/ci.yml", false},
		{"docs/ci.yml@refs/heads/x", false},
		{".github/workflows/ci.yml.bak", false},
		{"alpha/beta/.github/workflows/ci.yml@main", false},
	} {
		if got := workflowFile(c.path, "ci.yml"); got != c.want {
			t.Errorf("workflowFile(%q, ci.yml) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestWaitWorkflowRetriesTransientErrors(t *testing.T) {
	boom := errors.New("boom")
	api := &fakeAPI{runs: func(n int) ([]github.Run, error) {
		if n <= 3 {
			return nil, boom
		}
		return []github.Run{run(1, wf, "push", "completed", "success")}, nil
	}}
	p, _ := fakePoll()
	// Three errors in a row are tolerated; the fourth call succeeds.
	if err := WaitWorkflow(context.Background(), api, p, subj, "deploy.yml"); err != nil {
		t.Fatal(err)
	}
}

func TestWaitWorkflowReturnsPersistentError(t *testing.T) {
	boom := errors.New("boom")
	api := &fakeAPI{runs: func(int) ([]github.Run, error) { return nil, boom }}
	p, _ := fakePoll()
	err := WaitWorkflow(context.Background(), api, p, subj, "deploy.yml")
	if !errors.Is(err, boom) || api.calls != 4 {
		t.Fatalf("err %v calls %d", err, api.calls)
	}
}

const bot = "deploy-bot[bot]"

func by(login, body string) github.Comment { return github.Comment{Body: body, Login: login} }

func TestWaitCommentOnThirdPoll(t *testing.T) {
	api := &fakeAPI{comments: func(n int) ([]github.Comment, error) {
		if n < 3 {
			return []github.Comment{by(bot, "hello")}, nil
		}
		return []github.Comment{by(bot, "hello"), by(bot, "please /deploy now")}, nil
	}}
	p, sleeps := fakePoll()
	if _, err := WaitComment(context.Background(), api, p, subj, "/deploy", []string{bot}); err != nil {
		t.Fatal(err)
	}
	if api.calls != 3 || *sleeps != 2 {
		t.Errorf("calls %d sleeps %d", api.calls, *sleeps)
	}
}

// Anyone can comment on a public pull request. A comment with the text by someone else, even an earlier one, never
// ends the wait; the allowed author's comment, when it comes, does.
func TestWaitCommentSkipsOtherAuthors(t *testing.T) {
	forged := []github.Comment{
		by("mallory", "Preview (commit aaaaaaa)"),
		by("deploy-bot", "Preview (commit aaaaaaa)"),            // the app's name without [bot] is a user's login
		by("deploy-bot[bot]x", "Preview (commit aaaaaaa)"),      // not the same login
		by("", "Preview (commit aaaaaaa)"),                      // a deleted account
		by(bot, "Preview (commit bbbbbbb) for an older commit"), // the right author, not the text
	}
	api := &fakeAPI{comments: func(n int) ([]github.Comment, error) {
		if n < 3 {
			return forged, nil
		}
		return append(slices.Clone(forged), by(bot, "Preview (commit aaaaaaa)")), nil
	}}
	p, sleeps := fakePoll()
	if _, err := WaitComment(context.Background(), api, p, subj, "Preview (commit aaaaaaa)", []string{bot}); err != nil {
		t.Fatal(err)
	}
	if api.calls != 3 || *sleeps != 2 {
		t.Errorf("calls %d sleeps %d: a comment by another author ended the wait", api.calls, *sleeps)
	}
}

// Logins are compared without regard to case, as GitHub compares them, and any listed author counts.
func TestWaitCommentAuthorIgnoresCase(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api := &fakeAPI{comments: func(n int) ([]github.Comment, error) {
		if n > 1 {
			cancel() // a second poll means the first did not match
		}
		return []github.Comment{by("Deploy-Bot[BOT]", "ready")}, nil
	}}
	p, _ := fakePoll()
	if _, err := WaitComment(ctx, api, p, subj, "ready", []string{"alpha", "deploy-bot[bot]"}); err != nil {
		t.Fatal(err)
	}
	if api.calls != 1 {
		t.Errorf("calls %d, want the first poll to match", api.calls)
	}
}

// GitHub logins are ASCII: case folds only for ASCII, so a lookalike that Unicode folds to a letter of the author's
// login (the Kelvin sign to k, the long s to s) is another login.
func TestWaitCommentAuthorFoldsASCIIOnly(t *testing.T) {
	for _, tc := range []struct{ author, forged string }{
		{"kilo-bot[bot]", string(rune(0x212a)) + "ilo-bot[bot]"},    // the Kelvin sign
		{"sierra-bot[bot]", string(rune(0x17f)) + "ierra-bot[bot]"}, // the long s
	} {
		author, forged := tc.author, tc.forged
		if !strings.EqualFold(author, forged) {
			t.Fatalf("%q does not fold to %q: the test proves nothing", forged, author)
		}
		ctx, cancel := context.WithCancel(context.Background())
		api := &fakeAPI{comments: func(n int) ([]github.Comment, error) {
			if n > 1 {
				cancel()
			}
			return []github.Comment{by(forged, "ready")}, nil
		}}
		p, _ := fakePoll()
		_, err := WaitComment(ctx, api, p, subj, "ready", []string{author})
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("login %q released the wait for author %q (err %v)", forged, author, err)
		}
	}
}

// When only another author posted the text, the wait runs to its end and says whose comment it skipped, quoted and
// bounded, so a missing [bot] in the config is easy to spot.
func TestWaitCommentSaysWhoseCommentItSkipped(t *testing.T) {
	cause := errors.New("target timeout")
	ctx, cancel := context.WithCancelCause(context.Background())
	api := &fakeAPI{comments: func(n int) ([]github.Comment, error) {
		if n == 2 {
			cancel(cause)
		}
		return []github.Comment{by("deploy-bot\n"+strings.Repeat("x", 60), "ready")}, nil
	}}
	p, _ := fakePoll()
	seen, err := WaitComment(ctx, api, p, subj, "ready", []string{bot})
	if !errors.Is(err, cause) {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(seen, `a comment with the text is by "deploy-bot\n`) || strings.Contains(seen, "\n") ||
		strings.Count(seen, "x") > 40 || !strings.Contains(seen, `"deploy-bot[bot]"`) {
		t.Errorf("seen %q", seen)
	}
}

// A wait with no author would accept anyone's comment: it fails at once, whatever built it.
func TestWaitCommentWithoutAuthorFailsClosed(t *testing.T) {
	api := &fakeAPI{comments: func(int) ([]github.Comment, error) {
		return []github.Comment{by("mallory", "ready")}, nil
	}}
	p, _ := fakePoll()
	_, err := WaitComment(context.Background(), api, p, subj, "ready", nil)
	if err == nil || !strings.Contains(err.Error(), "author") || api.calls != 0 {
		t.Fatalf("err %v calls %d", err, api.calls)
	}
}

type fakeHosted struct{ codes []int }

func (f *fakeHosted) Get(context.Context, string) (int, []byte, error) {
	c := f.codes[0]
	if len(f.codes) > 1 {
		f.codes = f.codes[1:]
	}
	return c, nil, nil
}

func TestWaitURLUntil2xx(t *testing.T) {
	h := &fakeHosted{codes: []int{503, 503, 200}}
	p, sleeps := fakePoll()
	if err := WaitURL(context.Background(), h, p, "https://example.test/"); err != nil {
		t.Fatal(err)
	}
	if *sleeps != 2 {
		t.Errorf("sleeps %d", *sleeps)
	}
}

func TestWaitReturnsCancelCause(t *testing.T) {
	cause := errors.New("timed out")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	p, _ := fakePoll()
	p.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	err := WaitURL(ctx, &fakeHosted{codes: []int{503}}, p, "https://example.test/")
	if !errors.Is(err, cause) {
		t.Fatalf("err %v", err)
	}
}
