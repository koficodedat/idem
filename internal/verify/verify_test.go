package verify

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/github"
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
	if got, _ := Trusted(" a, b ,,", "owner", "User"); strings.Join(got, ",") != "a,b" {
		t.Errorf("list %v", got)
	}
	if got, _ := Trusted("", "kofi", "User"); strings.Join(got, ",") != "kofi" {
		t.Errorf("owner fallback %v", got)
	}
	if _, err := Trusted("", "tuulbelt", "Organization"); err == nil || !strings.Contains(err.Error(), "set the repository variable IDEM_TRUSTED") {
		t.Errorf("org without IDEM_TRUSTED: %v", err)
	}
}
