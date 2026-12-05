package postdeploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/github"
)

type fakeGit struct {
	dirty    int
	head     string
	branch   string
	refs     map[string]string
	ancestor bool
	fetched  []string
	fetchErr error
}

func (g *fakeGit) Dirty() (int, error)     { return g.dirty, nil }
func (g *fakeGit) Head() (string, error)   { return g.head, nil }
func (g *fakeGit) Branch() (string, error) { return g.branch, nil }
func (g *fakeGit) Fetch(_ context.Context, remote, branch string) error {
	g.fetched = append(g.fetched, remote+"/"+branch)
	return g.fetchErr
}
func (g *fakeGit) RevParse(ref string) (string, error) {
	v, ok := g.refs[ref]
	if !ok {
		return "", errors.New("unknown revision " + ref)
	}
	return v, nil
}
func (g *fakeGit) IsAncestor(a, d string) (bool, error) { return g.ancestor, nil }

type guardAPI struct {
	API
	pulls    []github.Pull
	statuses []github.Status
	pull     github.Pull
}

func (a *guardAPI) PullsForCommit(context.Context, string, string, string) ([]github.Pull, error) {
	return a.pulls, nil
}
func (a *guardAPI) Statuses(context.Context, string, string, string) ([]github.Status, error) {
	return a.statuses, nil
}
func (a *guardAPI) Pull(context.Context, string, string, int) (github.Pull, error) {
	return a.pull, nil
}

func openPull(n int, sha string) github.Pull {
	p := github.Pull{Number: n, State: "open"}
	p.Head.Sha = sha
	p.Base.Ref = "main"
	p.Base.Repo.FullName = "o/r"
	return p
}

func idemStatus(state, login string) github.Status {
	s := github.Status{ID: 1, Context: "idem", State: state, CreatedAt: time.Unix(100, 0)}
	s.Creator = &struct {
		Login string `json:"login"`
	}{login}
	return s
}

const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func prInput() (GuardInput, *fakeGit, *guardAPI) {
	g := &fakeGit{head: shaA, branch: "feature", refs: map[string]string{"origin/main": shaB}, ancestor: true}
	a := &guardAPI{pulls: []github.Pull{openPull(7, shaA)}, statuses: []github.Status{idemStatus("success", "alpha")}}
	return GuardInput{
		Git: g, API: a, Target: &config.Target{Name: "site", On: "pull_request"},
		Owner: "o", Repo: "r", DefaultBranch: "main", Trusted: []string{"alpha"},
	}, g, a
}

func pushInput() (GuardInput, *fakeGit) {
	g := &fakeGit{head: shaA, branch: "main", refs: map[string]string{"origin/main": shaA}}
	return GuardInput{
		Git: g, API: &guardAPI{}, Target: &config.Target{Name: "site", On: "push"},
		Owner: "o", Repo: "r", DefaultBranch: "main",
	}, g
}

func wantGuard(t *testing.T, err error, parts ...string) {
	t.Helper()
	var ge *GuardError
	if !errors.As(err, &ge) {
		t.Fatalf("want a *GuardError, got %v", err)
	}
	for _, p := range parts {
		if !strings.Contains(ge.Msg, p) {
			t.Errorf("message %q lacks %q", ge.Msg, p)
		}
	}
}

func TestGuardPullRequestPasses(t *testing.T) {
	in, g, _ := prInput()
	s, err := CheckGuards(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	want := Subject{Owner: "o", Repo: "r", Sha: shaA, PR: 7, On: "pull_request"}
	if s != want {
		t.Errorf("subject = %+v, want %+v", s, want)
	}
	if len(g.fetched) != 1 || g.fetched[0] != "origin/main" {
		t.Errorf("fetched %v", g.fetched)
	}
}

func TestGuardDirtyTree(t *testing.T) {
	in, g, _ := prInput()
	g.dirty = 2
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "2", "commit or stash")
}

func TestGuardNoOpenPR(t *testing.T) {
	in, _, a := prInput()
	a.pulls = nil
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "no open pull request", "fork", "origin", "gh pr create")
}

func TestGuardClosedPRIgnored(t *testing.T) {
	in, _, a := prInput()
	a.pulls = []github.Pull{openPull(7, shaA)}
	a.pulls[0].State = "closed"
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "no open pull request")
}

func TestGuardHeadNotPRHead(t *testing.T) {
	in, _, a := prInput()
	a.pulls = []github.Pull{openPull(7, shaB)}
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "no open pull request")
}

func TestGuardBehindDefault(t *testing.T) {
	in, g, _ := prInput()
	g.ancestor = false
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "origin/main", "git merge origin/main")
}

func TestGuardMissingOriginDefault(t *testing.T) {
	in, g, _ := prInput()
	g.refs = map[string]string{}
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "origin/main", "git fetch origin main")
}

func TestGuardIdemStatus(t *testing.T) {
	cases := []struct {
		name     string
		statuses []github.Status
		ok       bool
		want     string
	}{
		{"absent", nil, false, "idem run"},
		{"failure", []github.Status{idemStatus("failure", "alpha")}, false, "idem run"},
		{"pending", []github.Status{idemStatus("pending", "alpha")}, false, "idem run"},
		{"untrusted", []github.Status{idemStatus("success", "mallory")}, false, "IDEM_TRUSTED"},
		{"trusted", []github.Status{idemStatus("success", "alpha")}, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in, _, a := prInput()
			a.statuses = c.statuses
			_, err := CheckGuards(context.Background(), in)
			if c.ok {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantGuard(t, err, c.want)
		})
	}
}

func TestGuardPushPasses(t *testing.T) {
	in, g := pushInput()
	s, err := CheckGuards(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	want := Subject{Owner: "o", Repo: "r", Sha: shaA, On: "push"}
	if s != want {
		t.Errorf("subject = %+v, want %+v", s, want)
	}
	if len(g.fetched) != 1 {
		t.Errorf("fetched %v", g.fetched)
	}
}

func TestGuardPushDirty(t *testing.T) {
	in, g := pushInput()
	g.dirty = 1
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "commit or stash")
}

func TestGuardPushWrongBranch(t *testing.T) {
	in, g := pushInput()
	g.branch = "feature"
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "feature", "git switch main")
}

func TestGuardPushDetached(t *testing.T) {
	in, g := pushInput()
	g.branch = ""
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "detached", "git switch main")
}

func TestGuardPushBehind(t *testing.T) {
	in, g := pushInput()
	g.refs["origin/main"] = shaB
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "origin/main", "git pull")
}

func TestGuardUnknownTrigger(t *testing.T) {
	in, _ := pushInput()
	in.Target.On = "schedule"
	if _, err := CheckGuards(context.Background(), in); err == nil {
		t.Fatal("want an error")
	}
}

func TestGuardRecheckPullRequest(t *testing.T) {
	in, _, a := prInput()
	s := Subject{Owner: "o", Repo: "r", Sha: shaA, PR: 7, On: "pull_request"}
	a.pull = openPull(7, shaA)
	if err := Recheck(context.Background(), in, s); err != nil {
		t.Fatal(err)
	}
	a.pull = openPull(7, shaB)
	wantGuard(t, Recheck(context.Background(), in, s), "moved", "idem run")
}

func TestGuardRecheckPush(t *testing.T) {
	in, g := pushInput()
	s := Subject{Owner: "o", Repo: "r", Sha: shaA, On: "push"}
	if err := Recheck(context.Background(), in, s); err != nil {
		t.Fatal(err)
	}
	g.refs["origin/main"] = shaB
	wantGuard(t, Recheck(context.Background(), in, s), "moved", "origin/main")
}

func TestGuardStackedPRRefused(t *testing.T) {
	in, _, a := prInput()
	a.pulls[0].Base.Ref = "release"
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "release", "main", "#7")
}

func TestGuardOtherBaseRepoRefused(t *testing.T) {
	in, _, a := prInput()
	a.pulls[0].Base.Repo.FullName = "x/r"
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "x/r", "o/r")
}

func TestGuardBaseRepoCaseInsensitive(t *testing.T) {
	in, _, a := prInput()
	a.pulls[0].Base.Repo.FullName = "O/R"
	if _, err := CheckGuards(context.Background(), in); err != nil {
		t.Fatal(err)
	}
}

func TestGuardTwoMatchingPRsRefused(t *testing.T) {
	in, _, a := prInput()
	a.pulls = append(a.pulls, openPull(8, shaA))
	_, err := CheckGuards(context.Background(), in)
	wantGuard(t, err, "#7", "#8", "close all but one")
}

func TestGuardMatchAmongOthersPasses(t *testing.T) {
	in, _, a := prInput()
	stacked := openPull(5, shaA)
	stacked.Base.Ref = "release"
	a.pulls = []github.Pull{stacked, openPull(7, shaA), openPull(9, shaB)}
	s, err := CheckGuards(context.Background(), in)
	if err != nil || s.PR != 7 {
		t.Fatalf("%+v, %v", s, err)
	}
}
