package verify

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/status"
)

type fakeAPI struct {
	tree     string
	treeErrs int
	polls    int
	statuses func(sha string, poll int) []github.Status
	pulls    []github.Pull
}

func (f *fakeAPI) CommitTree(_ context.Context, _, _, _ string) (string, error) {
	if f.treeErrs > 0 {
		f.treeErrs--
		return "", errors.New("502")
	}
	return f.tree, nil
}

func (f *fakeAPI) Statuses(_ context.Context, _, _, s string) ([]github.Status, error) {
	if s == sha {
		f.polls++
	}
	return f.statuses(s, f.polls), nil
}

func (f *fakeAPI) PullsForCommit(context.Context, string, string, string) ([]github.Pull, error) {
	return f.pulls, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time                           { return c.t }
func (c *clock) sleep(_ context.Context, d time.Duration) { c.t = c.t.Add(d) }

func params(c *clock) Params {
	return Params{Owner: "o", Repo: "r", Sha: sha, Rules: rules, Wait: 4 * time.Minute, Out: &bytes.Buffer{}, Now: c.now, Sleep: c.sleep}
}

func TestRunWaitsForTheStatusThenPasses(t *testing.T) {
	c := &clock{t0}
	api := &fakeAPI{tree: tree, treeErrs: 2, statuses: func(_ string, poll int) []github.Status {
		if poll < 3 {
			return nil
		}
		return []github.Status{st(1, "success", ok(tree), "koficodedat", t0)}
	}}
	v := Run(context.Background(), api, params(c))
	if v.Kind != Pass || api.polls != 3 {
		t.Fatalf("%+v after %d polls", v, api.polls)
	}
}

func TestRunFailsAtTheDeadline(t *testing.T) {
	c := &clock{t0}
	api := &fakeAPI{tree: tree, statuses: func(string, int) []github.Status { return nil }}
	v := Run(context.Background(), api, params(c))
	if v.Kind != Fail || !strings.Contains(v.Message, "no idem status") || c.t.Sub(t0) < 4*time.Minute {
		t.Fatalf("%+v at +%s", v, c.t.Sub(t0))
	}
}

func TestRunFailsAtOnceOnATrustedPending(t *testing.T) {
	c := &clock{t0}
	api := &fakeAPI{tree: tree, statuses: func(_ string, poll int) []github.Status {
		if poll < 2 {
			return nil // nothing posted yet: keep polling, as before
		}
		return []github.Status{st(1, "pending", status.FormatQueued(tree, 1, "3m"), "koficodedat", t0)}
	}}
	v := Run(context.Background(), api, params(c))
	if v.Kind != Fail || !strings.Contains(v.Message, "queued #1") || api.polls != 2 || c.t.Sub(t0) > 30*time.Second {
		t.Fatalf("%+v after %d polls, +%s", v, api.polls, c.t.Sub(t0))
	}
}

func TestRunIgnoresAnUntrustedPending(t *testing.T) {
	c := &clock{t0}
	api := &fakeAPI{tree: tree, statuses: func(string, int) []github.Status {
		return []github.Status{st(1, "pending", status.FormatQueued(tree, 1, "3m"), "mallory", t0)}
	}}
	v := Run(context.Background(), api, params(c))
	if v.Kind != Fail || !strings.Contains(v.Message, "no idem status") || c.t.Sub(t0) < 4*time.Minute {
		t.Fatalf("%+v at +%s", v, c.t.Sub(t0))
	}
}

func TestRunOnMainTakesThePRHeadPassOverAPending(t *testing.T) {
	c := &clock{t0}
	head := strings.Repeat("e", 40)
	merged := t0
	api := &fakeAPI{tree: tree, statuses: func(s string, _ int) []github.Status {
		if s == head {
			return []github.Status{st(1, "success", ok(tree), "koficodedat", t0)}
		}
		return []github.Status{st(2, "pending", status.FormatQueued(tree, 1, ""), "koficodedat", t0)}
	}}
	api.pulls = []github.Pull{{MergedAt: &merged, MergeCommitSha: sha}}
	api.pulls[0].Head.Sha = head
	p := params(c)
	p.IsMain = true
	if v := Run(context.Background(), api, p); v.Kind != Pass || !strings.Contains(v.Message, "via merged PR head eeeeeee") || c.t != t0 {
		t.Fatalf("%+v at +%s", v, c.t.Sub(t0))
	}
}

// On main the merged PR may not be linked to the commit yet, so a pending waits out the poll before it fails.
func TestRunOnMainWaitsOutAPendingWithNoMergedPR(t *testing.T) {
	c := &clock{t0}
	api := &fakeAPI{tree: tree, statuses: func(string, int) []github.Status {
		return []github.Status{st(2, "pending", status.FormatQueued(tree, 1, ""), "koficodedat", t0)}
	}}
	p := params(c)
	p.IsMain = true
	if v := Run(context.Background(), api, p); v.Kind != Fail || !strings.Contains(v.Message, "Waiting for the local idem run") || c.t.Sub(t0) < 4*time.Minute {
		t.Fatalf("%+v at +%s", v, c.t.Sub(t0))
	}
}

// The pull-request link can show up on a later poll; the PR head's pass then wins over the pending.
func TestRunOnMainTakesThePRHeadPassOnceTheLinkAppears(t *testing.T) {
	c := &clock{t0}
	head := strings.Repeat("e", 40)
	merged := t0
	polls := 0
	api := &linkLater{fakeAPI: fakeAPI{tree: tree, statuses: func(s string, _ int) []github.Status {
		if s == head {
			return []github.Status{st(1, "success", ok(tree), "koficodedat", t0)}
		}
		return []github.Status{st(2, "pending", status.FormatQueued(tree, 1, ""), "koficodedat", t0)}
	}}, polls: &polls}
	api.pulls = []github.Pull{{MergedAt: &merged, MergeCommitSha: sha}}
	api.pulls[0].Head.Sha = head
	p := params(c)
	p.IsMain = true
	v := Run(context.Background(), api, p)
	if v.Kind != Pass || !strings.Contains(v.Message, "via merged PR head eeeeeee") || polls < 3 || c.t.Sub(t0) >= 4*time.Minute {
		t.Fatalf("%+v after %d pull lookups, +%s", v, polls, c.t.Sub(t0))
	}
}

// linkLater answers the pull-request lookup with nothing for the first two calls.
type linkLater struct {
	fakeAPI
	polls *int
}

func (l *linkLater) PullsForCommit(ctx context.Context, o, r, s string) ([]github.Pull, error) {
	*l.polls++
	if *l.polls < 3 {
		return nil, nil
	}
	return l.fakeAPI.PullsForCommit(ctx, o, r, s)
}

func TestRunOnMainUsesMergedPR(t *testing.T) {
	c := &clock{t0}
	head := strings.Repeat("e", 40)
	merged := t0
	api := &fakeAPI{tree: tree, statuses: func(s string, _ int) []github.Status {
		if s == head {
			return []github.Status{st(1, "success", ok(tree), "koficodedat", t0)}
		}
		return nil
	}}
	api.pulls = []github.Pull{{MergedAt: &merged, MergeCommitSha: sha}}
	api.pulls[0].Head.Sha = head
	p := params(c)
	p.IsMain = true
	if v := Run(context.Background(), api, p); v.Kind != Pass || !strings.Contains(v.Message, "via merged PR head eeeeeee") {
		t.Fatalf("%+v", v)
	}
}

func TestTrusted(t *testing.T) {
	if got, _ := Trusted(ParseTrusted(" a, b ,,"), "owner", "User"); strings.Join(got, ",") != "a,b" {
		t.Errorf("list %v", got)
	}
	if got, _ := Trusted(ParseTrusted(""), "kofi", "User"); strings.Join(got, ",") != "kofi" {
		t.Errorf("owner fallback %v", got)
	}
	if len(ParseTrusted(" , ,")) != 0 {
		t.Error("commas and spaces parsed as logins")
	}
	if _, err := Trusted(ParseTrusted(", "), "tuulbelt", "Organization"); err == nil || !strings.Contains(err.Error(), "set the repository variable IDEM_TRUSTED") {
		t.Errorf("org with an empty IDEM_TRUSTED: %v", err)
	}
}

func TestCommitLookupRetriesUntilTheDeadline(t *testing.T) {
	c := &clock{t0}
	api := &fakeAPI{tree: tree, treeErrs: 6, statuses: func(string, int) []github.Status {
		return []github.Status{st(1, "success", ok(tree), "koficodedat", t0)}
	}}
	if v := Run(context.Background(), api, params(c)); v.Kind != Pass {
		t.Fatalf("a lookup that recovers after 30 s must pass within a 4 min wait: %+v", v)
	}
}

type flakyPulls struct{ fakeAPI }

func (f *flakyPulls) PullsForCommit(context.Context, string, string, string) ([]github.Pull, error) {
	return nil, errors.New("pulls broken")
}

func TestMainOwnStatusDoesNotNeedPulls(t *testing.T) {
	c := &clock{t0}
	api := &flakyPulls{fakeAPI{tree: tree, statuses: func(string, int) []github.Status {
		return []github.Status{st(1, "success", ok(tree), "koficodedat", t0)}
	}}}
	p := params(c)
	p.IsMain = true
	if v := Run(context.Background(), api, p); v.Kind != Pass || c.t != t0 {
		t.Fatalf("%+v after %s", v, c.t.Sub(t0))
	}
}

type failingStatuses struct{ fakeAPI }

func (f *failingStatuses) Statuses(context.Context, string, string, string) ([]github.Status, error) {
	f.polls++
	return nil, errors.New("boom")
}

func TestCancelStopsTheErrorRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	api := &failingStatuses{fakeAPI{tree: tree}}
	p := params(&clock{t0})
	p.Sleep = func(context.Context, time.Duration) {} // returns at once, like time.After on a done context
	if v := Run(ctx, api, p); v.Kind != Fail || !strings.Contains(v.Message, "cancelled") || api.polls > 1 {
		t.Fatalf("%+v after %d polls", v, api.polls)
	}
}
