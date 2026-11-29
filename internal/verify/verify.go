package verify

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/github"
)

// DefaultWait is how long verify polls for the status (design §7.3).
const DefaultWait = 4 * time.Minute

// ParseTrusted splits IDEM_TRUSTED into logins, dropping empty entries.
func ParseTrusted(env string) []string {
	var out []string
	for _, l := range strings.Split(env, ",") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Trusted resolves the trusted logins: the listed ones when there are any, else the repo owner when the owner is
// a user. An org-owned repo must list logins: an organization never posts statuses (D-19).
func Trusted(listed []string, owner, ownerType string) ([]string, error) {
	if len(listed) > 0 {
		return listed, nil
	}
	if ownerType == "Organization" {
		return nil, fmt.Errorf("%s is an organization: set the repository variable IDEM_TRUSTED to the logins whose machines may attest", owner)
	}
	return []string{owner}, nil
}

// RulesFrom reads the rules a commit's .idem.yml sets.
func RulesFrom(c *config.Config, trusted []string) Rules {
	var platforms []string
	for p := range c.Image.Platforms {
		platforms = append(platforms, p)
	}
	sort.Strings(platforms)
	return Rules{Trusted: trusted, Platforms: platforms, MinIdem: c.Idem}
}

// API is the GitHub surface verify needs.
type API interface {
	CommitTree(ctx context.Context, owner, repo, sha string) (string, error)
	Statuses(ctx context.Context, owner, repo, sha string) ([]github.Status, error)
	PullsForCommit(ctx context.Context, owner, repo, sha string) ([]github.Pull, error)
}

// Params configure one verification.
type Params struct {
	Owner, Repo, Sha string
	IsMain           bool
	Rules            Rules
	Wait             time.Duration
	Poll             time.Duration
	Out              io.Writer
	Now              func() time.Time
	Sleep            func(context.Context, time.Duration)
}

// Run polls until Decide passes or fails, and returns the final verdict.
func Run(ctx context.Context, api API, p Params) Verdict {
	if p.Poll == 0 {
		p.Poll = 10 * time.Second
	}
	if p.Now == nil {
		p.Now = time.Now
	}
	if p.Sleep == nil {
		p.Sleep = func(ctx context.Context, d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		}
	}
	deadline := p.Now().Add(p.Wait)
	var tree string
	for tree == "" {
		t, err := api.CommitTree(ctx, p.Owner, p.Repo, p.Sha)
		if err == nil {
			tree = t
			break
		}
		left := deadline.Sub(p.Now())
		if ctx.Err() != nil || left <= 0 {
			return Verdict{Fail, "could not read the commit from GitHub: " + err.Error()}
		}
		fmt.Fprintf(p.Out, "reading the commit failed (%v); retrying\n", err)
		p.Sleep(ctx, min(5*time.Second, left))
	}
	fmt.Fprintf(p.Out, "verifying %s (tree %s); trusted: %s\n", short(p.Sha), short(tree), strings.Join(p.Rules.Trusted, ", "))
	last := ""
	for {
		timedOut := !p.Now().Before(deadline)
		in := Input{Sha: p.Sha, Tree: tree, Rules: p.Rules, IsMain: p.IsMain, TimedOut: timedOut}
		var err error
		in.Own, err = api.Statuses(ctx, p.Owner, p.Repo, p.Sha)
		// The commit's own status decides first; the merged-PR fallback is fetched only when it is unresolved.
		if err == nil && p.IsMain && judge(in.Own, tree, p.Rules).Kind == "none" {
			in.MergedPR, err = mergedPR(ctx, api, p)
		}
		var v Verdict
		if err != nil {
			if ctx.Err() != nil {
				return Verdict{Fail, "cancelled while waiting for the idem status"}
			}
			fmt.Fprintf(p.Out, "GitHub request failed: %v\n", err)
			if !timedOut {
				p.Sleep(ctx, min(p.Poll, max(time.Second, deadline.Sub(p.Now()))))
				continue
			}
			v = Verdict{Fail, "could not read the commit statuses from GitHub"}
		} else {
			v = Decide(in)
		}
		if v.Kind != Wait {
			return v
		}
		if v.Message != last {
			fmt.Fprintln(p.Out, v.Message)
			last = v.Message
		}
		if ctx.Err() != nil {
			return Verdict{Fail, "cancelled while waiting for the idem status"}
		}
		p.Sleep(ctx, p.Poll)
	}
}

func mergedPR(ctx context.Context, api API, p Params) (*MergedPR, error) {
	pulls, err := api.PullsForCommit(ctx, p.Owner, p.Repo, p.Sha)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(pulls, func(pr github.Pull) bool { return pr.MergedAt != nil && pr.MergeCommitSha == p.Sha })
	if i < 0 {
		return nil, nil
	}
	head := pulls[i].Head.Sha
	statuses, err := api.Statuses(ctx, p.Owner, p.Repo, head)
	if err != nil {
		return nil, err
	}
	return &MergedPR{HeadSha: head, Statuses: statuses}, nil
}
